package discord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/ethereum/go-ethereum/common"
	log "github.com/sirupsen/logrus"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
)

const (
	colorSuccess = 0x0145B2 // DMD Cobalt
	colorInfo    = 0x27B7ED // DMD Summer Sky
	colorError   = 0xE74C3C

	startupStatusCheckTimeout = 5 * time.Second
	slashFastPathDeferDelay   = 750 * time.Millisecond
	slashStatusTimeout        = 10 * time.Second
	prefixStatusTimeout       = 5 * time.Second

	discordDialTimeout            = 3 * time.Second
	discordTCPKeepAlive           = 30 * time.Second
	discordDualStackFallbackDelay = 150 * time.Millisecond
	discordAPIRequestTimeout      = 20 * time.Second
	discordMaxIdleConns           = 8
	discordMaxIdleConnsPerHost    = 4
	discordIdleConnTimeout        = 30 * time.Second
	discordTLSHandshakeTimeout    = 3 * time.Second
	discordResponseHeaderTimeout  = 15 * time.Second
	discordExpectContinueTimeout  = 1 * time.Second

	optionAddress  = "address"
	logFieldUserID = "userID"
)

type Config struct {
	Token          string
	GuildID        string
	ChannelIDs     []string
	RoleIDs        []string
	Prefix         string
	FaucetURL      string
	BotSecret      string
	RequestTimeout time.Duration
}

type Bot struct {
	cfg        Config
	policy     *AccessPolicy
	backend    *FaucetClient
	session    *discordgo.Session
	registered []*discordgo.ApplicationCommand
}

func NewBot(cfg Config) (*Bot, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("discord bot token is required")
	}
	if strings.TrimSpace(cfg.FaucetURL) == "" {
		return nil, errors.New("faucet backend URL is required")
	}
	if strings.TrimSpace(cfg.BotSecret) == "" {
		return nil, errors.New("bot API secret is required")
	}

	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("create discord session: %w", err)
	}
	dg.Client = newDiscordHTTPClient()

	intents := discordgo.IntentsGuilds
	if strings.TrimSpace(cfg.Prefix) != "" {
		intents |= discordgo.IntentsGuildMessages | discordgo.IntentsMessageContent
	}

	dg.Identify.Intents = intents

	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = DefaultBackendTimeout
	}
	cfg.RequestTimeout = reqTimeout

	b := &Bot{
		cfg:     cfg,
		policy:  NewAccessPolicy(cfg.ChannelIDs, cfg.RoleIDs),
		backend: NewFaucetClientWithTimeout(cfg.FaucetURL, cfg.BotSecret, reqTimeout),
		session: dg,
	}

	dg.AddHandler(b.onInteractionCreate)
	if strings.TrimSpace(cfg.Prefix) != "" {
		dg.AddHandler(b.onMessageCreate)
	}

	return b, nil
}

func (b *Bot) Start(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, startupStatusCheckTimeout)
	defer cancel()

	if st, err := b.backend.Status(checkCtx); err != nil {
		log.WithError(err).Warn("Faucet backend not reachable yet at bot startup; continuing")
	} else {
		log.WithFields(log.Fields{
			"network": st.Network,
			"symbol":  st.Symbol,
			"payout":  st.Payout,
			"testnet": st.Testnet,
		}).Info("Connected to faucet backend")
	}

	if err := b.session.Open(); err != nil {
		return fmt.Errorf("open discord gateway connection: %w", err)
	}

	commands := []*discordgo.ApplicationCommand{
		{
			Name:        "faucet",
			Description: "Request tokens from the faucet",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        optionAddress,
					Description: "Your 0x wallet address",
					Required:    true,
				},
			},
		},
		{
			Name:        "faucet-info",
			Description: "Display faucet network, payout amount, cooldown, and balance",
		},
	}

	appID := b.session.State.User.ID
	guildID := strings.TrimSpace(b.cfg.GuildID)
	registered, err := b.session.ApplicationCommandBulkOverwrite(appID, guildID, commands)
	if err != nil {
		_ = b.session.Close()
		return fmt.Errorf("register slash commands: %w", err)
	}

	if guildID != "" {
		if _, clearErr := b.session.ApplicationCommandBulkOverwrite(appID, "", []*discordgo.ApplicationCommand{}); clearErr != nil {
			log.WithError(clearErr).Warn("Failed to clear stale global Discord slash commands")
		}
	}

	b.registered = registered

	log.WithFields(log.Fields{
		"appID":    appID,
		"guildID":  guildID,
		"commands": len(registered),
	}).Info("Discord bot is online and slash commands are registered")

	return nil
}

func (b *Bot) Close() error {
	return b.session.Close()
}

func (b *Bot) onInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	data := i.ApplicationCommandData()
	userID, _ := interactionIdentity(i)

	log.WithFields(log.Fields{
		"command":      data.Name,
		logFieldUserID: userID,
		"guildID":      i.GuildID,
		"channelID":    i.ChannelID,
	}).Info("Received Discord slash command")

	switch data.Name {
	case "faucet":
		b.handleSlashClaim(s, i, data)
	case "faucet-info":
		b.handleSlashInfo(s, i)
	default:
		log.WithField("command", data.Name).Warn("Unhandled Discord slash command")
		respondEphemeral(s, i, "This command is outdated. Please use `/faucet` or `/faucet-info`.")
	}
}

func (b *Bot) handleSlashClaim(s *discordgo.Session, i *discordgo.InteractionCreate, data discordgo.ApplicationCommandInteractionData) {
	userID, roles := interactionIdentity(i)
	if userID == "" {
		respondEphemeral(s, i, "Unable to identify Discord user.")
		return
	}

	if ok, reason := b.policy.CheckAccess(i.GuildID, i.ChannelID, roles); !ok {
		respondEphemeral(s, i, reason)
		return
	}

	opt := data.GetOption(optionAddress)
	if opt == nil {
		respondEphemeral(s, i, "Please provide a valid `0x` wallet address.")
		return
	}
	address := strings.TrimSpace(opt.StringValue())
	if msg := validateClientAddress(address); msg != "" {
		respondEphemeral(s, i, msg)
		return
	}

	type claimOutcome struct {
		resp *ClaimResponse
		err  error
	}
	resCh := make(chan claimOutcome, 1)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), b.requestTimeout())
		defer cancel()
		resp, err := b.backend.Claim(ctx, userID, address)
		resCh <- claimOutcome{resp: resp, err: err}
	}()

	// Fast path (slashFastPathDeferDelay): local cooldown/validation errors from the backend return in a few ms
	// so we can reply ephemerally and keep #faucet clean, while leaving >2s of headroom for the
	// outbound HTTPS call to Discord's API before Discord's strict 3s interaction deadline.
	timer := time.NewTimer(slashFastPathDeferDelay)
	defer timer.Stop()

	select {
	case out := <-resCh:
		if out.err != nil {
			log.WithFields(log.Fields{
				logFieldUserID: userID,
				optionAddress:  address,
				"error":        out.err,
			}).Warn("Discord faucet claim rejected")
			respondEphemeral(s, i, formatBackendError(out.err))
			return
		}
		embed := buildClaimEmbed(userID, out.resp)
		if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Embeds: []*discordgo.MessageEmbed{embed},
			},
		}); err != nil {
			log.WithError(err).Error("Failed to send Discord slash claim response")
		}
	case <-timer.C:
		if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		}); err != nil {
			log.WithError(err).Error("Failed to defer Discord slash claim interaction")
			return
		}
		out := <-resCh
		if out.err != nil {
			log.WithFields(log.Fields{
				logFieldUserID: userID,
				optionAddress:  address,
				"error":        out.err,
			}).Warn("Deferred Discord faucet claim failed")
			errMsg := formatBackendError(out.err)
			if _, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
				Content: &errMsg,
			}); err != nil {
				log.WithError(err).Error("Failed to edit deferred Discord error response")
			}
			return
		}
		embeds := []*discordgo.MessageEmbed{buildClaimEmbed(userID, out.resp)}
		if _, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Embeds: &embeds,
		}); err != nil {
			log.WithError(err).Error("Failed to edit deferred Discord claim response")
		}
	}
}

func (b *Bot) handleSlashInfo(s *discordgo.Session, i *discordgo.InteractionCreate) {
	_, roles := interactionIdentity(i)
	if ok, reason := b.policy.CheckAccess(i.GuildID, i.ChannelID, roles); !ok {
		respondEphemeral(s, i, reason)
		return
	}

	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		log.WithError(err).Error("Failed to defer Discord /faucet-info interaction")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), slashStatusTimeout)
	defer cancel()

	st, err := b.backend.Status(ctx)
	if err != nil {
		log.WithError(err).Warn("Discord /faucet-info backend status failed")
		errMsg := formatBackendError(err)

		if _, editErr := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: &errMsg,
		}); editErr != nil {
			log.WithError(editErr).Error("Failed to edit deferred Discord /faucet-info error")
		}

		return
	}

	embeds := []*discordgo.MessageEmbed{buildStatusEmbed(st)}
	if _, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Embeds: &embeds,
	}); err != nil {
		log.WithError(err).Error("Failed to edit deferred Discord /faucet-info response")
	}
}

func (b *Bot) onMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author == nil || m.Author.Bot {
		return
	}

	action, arg := ParsePrefixCommand(m.Content, b.cfg.Prefix)
	if action == PrefixNone {
		return
	}

	// Silently ignore prefix commands outside allowed channels to avoid cluttering general chat.
	if b.policy.HasChannelRestriction() {
		if _, ok := b.policy.channelSet[m.ChannelID]; !ok {
			return
		}
	}

	var roles []string
	if m.Member != nil {
		roles = m.Member.Roles
	}
	if ok, reason := b.policy.CheckAccess(m.GuildID, m.ChannelID, roles); !ok {
		replyText(s, m, reason)
		return
	}

	switch action {
	case PrefixHelp:
		replyText(s, m, fmt.Sprintf("Usage: `%s <0xAddress>` to claim tokens, or `%s info` for faucet status.", b.cfg.Prefix, b.cfg.Prefix))
	case PrefixInfo:
		ctx, cancel := context.WithTimeout(context.Background(), prefixStatusTimeout)
		defer cancel()
		st, err := b.backend.Status(ctx)
		if err != nil {
			replyText(s, m, formatBackendError(err))
			return
		}
		replyEmbed(s, m, buildStatusEmbed(st))
	case PrefixClaim:
		if msg := validateClientAddress(arg); msg != "" {
			replyText(s, m, msg)
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), b.requestTimeout())
		defer cancel()
		resp, err := b.backend.Claim(ctx, m.Author.ID, arg)

		if err != nil {
			replyText(s, m, formatBackendError(err))
			return
		}

		replyEmbed(s, m, buildClaimEmbed(m.Author.ID, resp))
	}
}

func interactionIdentity(i *discordgo.InteractionCreate) (string, []string) {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID, i.Member.Roles
	}

	if i.User != nil {
		return i.User.ID, nil
	}

	return "", nil
}

func validateClientAddress(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !chain.IsValidAddress(trimmed, false) {
		return "Invalid wallet address. Please provide a valid `0x` hexadecimal address."
	}

	if common.HexToAddress(trimmed) == (common.Address{}) {
		return "Zero address (`0x0000...0000`) is not eligible for faucet payouts."
	}

	return ""
}

func formatBackendError(err error) string {
	var be *BackendError
	if errors.As(err, &be) {
		if be.Code == "cooldown" && be.RetryAfterSeconds > 0 {
			wait := (time.Duration(be.RetryAfterSeconds) * time.Second).Round(time.Second)
			return fmt.Sprintf("Rate limit active. Please wait **%s** before claiming again.", wait)
		}

		if be.Message != "" {
			return be.Message
		}
	}

	return "Faucet service is temporarily unavailable. Please try again shortly."
}

func buildClaimEmbed(userID string, resp *ClaimResponse) *discordgo.MessageEmbed {
	txValue := fmt.Sprintf("`%s`", resp.TxHash)
	if resp.ExplorerURL != "" {
		txValue = fmt.Sprintf("[`%s`](%s)", resp.TxHash, resp.ExplorerURL)
	}

	return &discordgo.MessageEmbed{
		Title:       fmt.Sprintf("Sent %s %s", resp.Amount, resp.Symbol),
		Description: fmt.Sprintf("Funded `%s` for <@%s>", resp.Address, userID),
		Color:       colorSuccess,
		Fields: []*discordgo.MessageEmbedField{
			{
				Name:  "Transaction",
				Value: txValue,
			},
		},
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
}

func buildStatusEmbed(st *StatusResponse) *discordgo.MessageEmbed {
	title := st.Network + " Faucet"
	if st.Testnet {
		title += " [TESTNET]"
	}

	cooldownText := "Disabled"
	if st.CooldownMinutes > 0 {
		cooldownText = (time.Duration(st.CooldownMinutes) * time.Minute).String()
	}

	return &discordgo.MessageEmbed{
		Title: title,
		Color: colorInfo,
		Fields: []*discordgo.MessageEmbedField{
			{
				Name:   "Payout",
				Value:  fmt.Sprintf("%s %s", st.Payout, st.Symbol),
				Inline: true,
			},
			{
				Name:   "Cooldown",
				Value:  cooldownText,
				Inline: true,
			},
			{
				Name:   "Faucet Balance",
				Value:  fmt.Sprintf("%s %s", st.Balance, st.Symbol),
				Inline: true,
			},
			{
				Name:  "Faucet Account",
				Value: fmt.Sprintf("`%s`", st.Account),
			},
		},
	}
}

func respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, msg string) {
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: msg,
			Flags:   discordgo.MessageFlagsEphemeral,
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Parse: []discordgo.AllowedMentionType{},
			},
		},
	}); err != nil {
		log.WithError(err).Error("Failed to send ephemeral Discord interaction response")
	}
}

func replyText(s *discordgo.Session, m *discordgo.MessageCreate, content string) {
	if _, err := s.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
		Content:   content,
		Reference: m.Reference(),
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Parse:       []discordgo.AllowedMentionType{},
			RepliedUser: false,
		},
	}); err != nil {
		log.WithError(err).Error("Failed to send Discord channel text reply")
	}
}

func replyEmbed(s *discordgo.Session, m *discordgo.MessageCreate, embed *discordgo.MessageEmbed) {
	if _, err := s.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
		Embeds:    []*discordgo.MessageEmbed{embed},
		Reference: m.Reference(),
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Parse:       []discordgo.AllowedMentionType{},
			RepliedUser: false,
		},
	}); err != nil {
		log.WithError(err).Error("Failed to send Discord channel embed reply")
	}
}

func (b *Bot) requestTimeout() time.Duration {
	if b.cfg.RequestTimeout > 0 {
		return b.cfg.RequestTimeout
	}
	return DefaultBackendTimeout
}

func newDiscordHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:       discordDialTimeout,
		KeepAlive:     discordTCPKeepAlive,
		FallbackDelay: discordDualStackFallbackDelay,
	}

	return &http.Client{
		Timeout: discordAPIRequestTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			MaxIdleConns:          discordMaxIdleConns,
			MaxIdleConnsPerHost:   discordMaxIdleConnsPerHost,
			IdleConnTimeout:       discordIdleConnTimeout,
			TLSHandshakeTimeout:   discordTLSHandshakeTimeout,
			ResponseHeaderTimeout: discordResponseHeaderTimeout,
			ExpectContinueTimeout: discordExpectContinueTimeout,
		},
	}
}
