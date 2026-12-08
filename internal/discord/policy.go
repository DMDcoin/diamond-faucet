package discord

import (
	"fmt"
	"strings"
)

type AccessPolicy struct {
	allowedChannels []string
	channelSet      map[string]struct{}
	requiredRoles   []string
	roleSet         map[string]struct{}
}

func NewAccessPolicy(channelIDs, roleIDs []string) *AccessPolicy {
	p := &AccessPolicy{
		channelSet: make(map[string]struct{}),
		roleSet:    make(map[string]struct{}),
	}

	for _, raw := range channelIDs {
		for id := range strings.SplitSeq(raw, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}

			if _, exists := p.channelSet[id]; !exists {
				p.channelSet[id] = struct{}{}
				p.allowedChannels = append(p.allowedChannels, id)
			}
		}
	}

	for _, raw := range roleIDs {
		for id := range strings.SplitSeq(raw, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}

			if _, exists := p.roleSet[id]; !exists {
				p.roleSet[id] = struct{}{}
				p.requiredRoles = append(p.requiredRoles, id)
			}
		}
	}

	return p
}

func (p *AccessPolicy) HasChannelRestriction() bool {
	return len(p.channelSet) > 0
}

func (p *AccessPolicy) HasRoleRestriction() bool {
	return len(p.roleSet) > 0
}

func (p *AccessPolicy) CheckAccess(guildID, channelID string, memberRoles []string) (allowed bool, reason string) {
	if (p.HasChannelRestriction() || p.HasRoleRestriction()) && strings.TrimSpace(guildID) == "" {
		return false, "Faucet commands can only be used inside the Discord server."
	}

	if p.HasChannelRestriction() {
		if _, ok := p.channelSet[channelID]; !ok {
			mentions := make([]string, len(p.allowedChannels))
			for i, ch := range p.allowedChannels {
				mentions[i] = fmt.Sprintf("<#%s>", ch)
			}
			return false, fmt.Sprintf("Please use the faucet in %s.", strings.Join(mentions, " or "))
		}
	}

	if p.HasRoleRestriction() {
		hasRole := false
		for _, r := range memberRoles {
			if _, ok := p.roleSet[r]; ok {
				hasRole = true

				break
			}
		}

		if !hasRole {
			mentions := make([]string, len(p.requiredRoles))
			for i, r := range p.requiredRoles {
				mentions[i] = fmt.Sprintf("<@&%s>", r)
			}

			return false, fmt.Sprintf("You need one of the required roles (%s) to request funds.", strings.Join(mentions, ", "))
		}
	}

	return true, ""
}

type PrefixAction int

const (
	PrefixNone PrefixAction = iota
	PrefixClaim
	PrefixInfo
	PrefixHelp
)

// ParsePrefixCommand parses messages matching the configured prefix (e.g. "!faucet").
// Examples:
//
//	"!faucet 0xAb58..." -> (PrefixClaim, "0xAb58...")
//	"!faucet info"      -> (PrefixInfo, "")
//	"!faucet"           -> (PrefixHelp, "")
func ParsePrefixCommand(content, prefix string) (PrefixAction, string) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return PrefixNone, ""
	}

	trimmed := strings.TrimSpace(content)
	if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return PrefixNone, ""
	}

	rest := trimmed[len(prefix):]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '\n' {
		// Prevent "!faucetbot" from matching "!faucet"
		return PrefixNone, ""
	}

	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return PrefixHelp, ""
	}

	switch strings.ToLower(fields[0]) {
	case "info", "status":
		return PrefixInfo, ""
	case "help":
		return PrefixHelp, ""
	default:
		return PrefixClaim, fields[0]
	}
}
