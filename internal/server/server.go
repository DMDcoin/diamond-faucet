package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/urfave/negroni/v3"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
	"github.com/DMDcoin/diamond-faucet/internal/faucet"
	"github.com/DMDcoin/diamond-faucet/web"
)

const (
	// DefaultClaimRequestTimeout bounds the end-to-end duration of a public /api/claim request.
	DefaultClaimRequestTimeout = 35 * time.Second
	defaultHTTPReadTimeout     = 15 * time.Second
	defaultHTTPWriteTimeout    = 60 * time.Second
	defaultHTTPIdleTimeout     = 60 * time.Second
	writeTimeoutHeadroom       = 25 * time.Second
	defaultPayoutEther         = "1"
	minRetryAfterSeconds       = int64(1)
	msgMethodNotAllowed        = "Method not allowed"
	codeMethodNotAllowed       = "method_not_allowed"
)

type Server struct {
	faucet       *faucet.Service
	cfg          *Config
	claimTimeout time.Duration
	turnstile    *turnstileVerifier
	server       *http.Server
}

func NewServer(builder chain.TxBuilder, cfg *Config) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("server config is required")
	}

	if (strings.TrimSpace(cfg.TurnstileSiteKey) == "") != (strings.TrimSpace(cfg.TurnstileSecret) == "") {
		return nil, errors.New("both turnstile.sitekey and turnstile.secret must be configured together")
	}

	var allowedTurnstileHosts map[string]struct{}
	if strings.TrimSpace(cfg.TurnstileSecret) != "" {
		var err error
		allowedTurnstileHosts, err = parseTurnstileHostnames(cfg.TurnstileHostnames)
		if err != nil {
			return nil, err
		}

		if len(allowedTurnstileHosts) == 0 {
			return nil, errors.New("turnstile.hostnames (or TURNSTILE_HOSTNAMES) is required when Turnstile is enabled")
		}

		if !cfg.Testnet {
			if _, hasLocal := allowedTurnstileHosts["localhost"]; hasLocal {
				log.Warn("TURNSTILE_HOSTNAMES includes localhost on a non-testnet faucet; remove localhost in production")
			}

			if _, hasLoopback := allowedTurnstileHosts["127.0.0.1"]; hasLoopback {
				log.Warn("TURNSTILE_HOSTNAMES includes 127.0.0.1 on a non-testnet faucet; remove 127.0.0.1 in production")
			}
		}
	}

	payout := cfg.Payout
	if payout == nil {
		payout = chain.MustParseEther(defaultPayoutEther)
	}

	claimTimeout := cfg.ClaimTimeout
	if claimTimeout <= 0 {
		claimTimeout = DefaultClaimRequestTimeout
	}
	transferTimeout := max(faucet.DefaultTransferTimeout, claimTimeout-turnstileVerifyTimeout)

	svc, err := faucet.NewService(builder, faucet.Config{
		Network:         cfg.Network,
		Symbol:          cfg.Symbol,
		Payout:          payout,
		MaxBalance:      cfg.MaxBalance,
		IntervalMinutes: cfg.Interval,
		DataDir:         cfg.DataDir,
		ExplorerURL:     cfg.ExplorerURL,
		Testnet:         cfg.Testnet,
		ENSEnabled:      cfg.ENSEnabled,
		TransferTimeout: transferTimeout,
	})
	if err != nil {
		return nil, err
	}

	s := &Server{
		faucet:       svc,
		cfg:          cfg,
		claimTimeout: claimTimeout,
	}

	if strings.TrimSpace(cfg.TurnstileSecret) != "" {
		s.turnstile = newTurnstileVerifier(cfg.TurnstileSiteKey, cfg.TurnstileSecret, allowedTurnstileHosts)
	}

	n := negroni.New(negroni.NewRecovery(), negroni.NewLogger())
	n.UseHandler(s.setupRouter())

	s.server = &http.Server{
		Addr:         ":" + strconv.Itoa(cfg.HTTPPort),
		Handler:      n,
		ReadTimeout:  defaultHTTPReadTimeout,
		WriteTimeout: max(defaultHTTPWriteTimeout, claimTimeout+writeTimeoutHeadroom),
		IdleTimeout:  defaultHTTPIdleTimeout,
	}

	return s, nil
}

func (s *Server) Faucet() *faucet.Service {
	return s.faucet
}

func (s *Server) setupRouter() *http.ServeMux {
	router := http.NewServeMux()
	router.Handle("/", noCacheHTML(http.FileServer(web.Dist())))
	router.HandleFunc("/api/claim", s.handleClaim())
	router.HandleFunc("/api/info", s.handleInfo())
	router.HandleFunc("/healthz", s.handleHealth())

	if secret := strings.TrimSpace(s.cfg.BotSecret); secret != "" {
		router.HandleFunc("/api/internal/claim", requireBearerAuth(secret, s.handleInternalClaim()))
		router.HandleFunc("/api/internal/status", requireBearerAuth(secret, s.handleInternalStatus()))
	}

	return router
}

func noCacheHTML(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) Run() {
	log.Infof("Starting http server on port %d", s.cfg.HTTPPort)
	if err := s.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Server failed to start: %v", err)
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	httpErr := s.server.Shutdown(ctx)
	storeErr := s.faucet.Close()

	return errors.Join(httpErr, storeErr)
}

func (s *Server) handleClaim() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			_ = renderJSON(w, claimResponse{Message: msgMethodNotAllowed}, http.StatusMethodNotAllowed)

			return
		}

		if err := validatePublicClaimRequest(r); err != nil {
			if mr, ok := errors.AsType[*malformedRequest](err); ok {
				_ = renderJSON(w, claimResponse{Message: mr.message}, mr.status)
			} else {
				_ = renderJSON(w, claimResponse{Message: http.StatusText(http.StatusBadRequest)}, http.StatusBadRequest)
			}

			return
		}

		var req claimRequest
		if err := decodeJSONBody(r, &req); err != nil {
			if mr, ok := errors.AsType[*malformedRequest](err); ok {
				_ = renderJSON(w, claimResponse{Message: mr.message}, mr.status)
			} else {
				_ = renderJSON(w, claimResponse{Message: http.StatusText(http.StatusInternalServerError)}, http.StatusInternalServerError)
			}

			return
		}

		claimCtx, cancel := context.WithTimeout(r.Context(), s.claimTimeout)
		defer cancel()

		rawIP := faucet.ExtractClientIPFromHeaders(s.cfg.ProxyCount, r.RemoteAddr, r.Header.Values("X-Forwarded-For"))
		ipKey := faucet.IPKey(rawIP)
		normalizedIP := faucet.NormalizeIPKey(rawIP)

		balanceChecked := false
		if s.turnstile != nil {
			// Pre-validate address, cooldown, and balance cap before spending single-use Turnstile tokens.
			if _, err := s.faucet.CheckPreClaimForSubject(claimCtx, req.Address, faucet.SourceWeb, normalizedIP, ipKey); err != nil {
				writePublicDomainError(w, err)

				return
			}

			balanceChecked = true
			token := strings.TrimSpace(r.Header.Get("cf-turnstile-response"))
			if !s.turnstile.Verify(claimCtx, token) {
				_ = renderJSON(w, claimResponse{Message: "Turnstile verification failed, please try again"}, http.StatusBadRequest)

				return
			}
		}

		res, err := s.faucet.Claim(claimCtx, faucet.ClaimInput{
			Address:        req.Address,
			Source:         faucet.SourceWeb,
			Subject:        normalizedIP,
			SubjectKeys:    []string{ipKey},
			BalanceChecked: balanceChecked,
		})
		if err != nil {
			writePublicDomainError(w, err)

			return
		}

		_ = renderJSON(w, claimResponse{
			Message:     fmt.Sprintf("Txhash: %s", res.TxHash),
			TxHash:      res.TxHash,
			ExplorerURL: res.ExplorerURL,
		}, http.StatusOK)
	}
}

func (s *Server) handleInfo() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)

			return
		}

		info := s.faucet.Info()

		_ = renderJSON(w, infoResponse{
			Account:          info.Account,
			Network:          info.Network,
			Symbol:           info.Symbol,
			Payout:           info.Payout,
			CooldownMinutes:  info.CooldownMinutes,
			ExplorerURL:      info.ExplorerURL,
			Testnet:          info.Testnet,
			ENSEnabled:       info.ENSEnabled,
			TurnstileSiteKey: strings.TrimSpace(s.cfg.TurnstileSiteKey),
		}, http.StatusOK)
	}
}

func (s *Server) handleHealth() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			_ = renderJSON(w, healthResponse{Status: codeMethodNotAllowed}, http.StatusMethodNotAllowed)
			return
		}
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("rpc")))
		checkRPC := q == "1" || q == "true"
		status, err := s.faucet.Health(r.Context(), checkRPC)
		if err != nil {
			log.WithError(err).Warn("Health check failed")
			_ = renderJSON(w, healthResponse{Status: "unhealthy"}, http.StatusServiceUnavailable)
			return
		}
		_ = renderJSON(w, healthResponse{
			Status:  "ok",
			Account: status.Account,
			Balance: status.Balance,
			Symbol:  status.Symbol,
		}, http.StatusOK)
	}
}

func (s *Server) handleInternalClaim() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			_ = renderJSON(w, internalClaimResponse{
				Code:    codeMethodNotAllowed,
				Message: msgMethodNotAllowed,
			}, http.StatusMethodNotAllowed)
			return
		}

		var req internalClaimRequest
		if err := decodeJSONBody(r, &req); err != nil {
			var mr *malformedRequest
			if errors.As(err, &mr) {
				_ = renderJSON(w, internalClaimResponse{Code: "bad_request", Message: mr.message}, mr.status)
			} else {
				_ = renderJSON(w, internalClaimResponse{Code: "internal_error", Message: "Invalid request"}, http.StatusBadRequest)
			}
			return
		}

		userID := strings.TrimSpace(req.DiscordUserID)
		if !isValidSnowflake(userID) {
			_ = renderJSON(w, internalClaimResponse{
				Code:    "invalid_discord_user",
				Message: "invalid discord_user_id",
			}, http.StatusBadRequest)
			return
		}

		res, err := s.faucet.Claim(r.Context(), faucet.ClaimInput{
			Address:     req.Address,
			Source:      faucet.SourceDiscord,
			Subject:     userID,
			SubjectKeys: []string{faucet.DiscordUserKey(userID)},
		})
		if err != nil {
			writeInternalDomainError(w, err)
			return
		}

		_ = renderJSON(w, internalClaimResponse{
			Message:     fmt.Sprintf("Sent %s %s", res.Amount, res.Symbol),
			Address:     res.Address,
			TxHash:      res.TxHash,
			ExplorerURL: res.ExplorerURL,
			Amount:      res.Amount,
			Symbol:      res.Symbol,
		}, http.StatusOK)
	}
}

func (s *Server) handleInternalStatus() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			_ = renderJSON(w, internalClaimResponse{
				Code:    codeMethodNotAllowed,
				Message: msgMethodNotAllowed,
			}, http.StatusMethodNotAllowed)
			return
		}
		st, err := s.faucet.Status(r.Context())
		if err != nil {
			log.WithError(err).Error("Internal status check failed")
			_ = renderJSON(w, internalClaimResponse{
				Code:    "unavailable",
				Message: "Faucet backend unavailable",
			}, http.StatusServiceUnavailable)
			return
		}

		_ = renderJSON(w, internalStatusResponse{
			Account:         st.Account,
			Network:         st.Network,
			Symbol:          st.Symbol,
			Payout:          st.Payout,
			CooldownMinutes: st.CooldownMinutes,
			ExplorerURL:     st.ExplorerURL,
			Testnet:         st.Testnet,
			Balance:         st.Balance,
			BalanceWei:      st.BalanceWei,
			TotalClaims:     st.TotalClaims,
		}, http.StatusOK)
	}
}

func writePublicDomainError(w http.ResponseWriter, err error) {
	var cdErr *faucet.CooldownError
	var capErr *faucet.BalanceCapError

	switch {
	case errors.Is(err, faucet.ErrInvalidAddress):
		_ = renderJSON(w, claimResponse{Message: "invalid address"}, http.StatusBadRequest)
	case errors.Is(err, faucet.ErrForbiddenAddress):
		_ = renderJSON(w, claimResponse{Message: err.Error()}, http.StatusBadRequest)
	case errors.As(err, &capErr):
		_ = renderJSON(w, claimResponse{Message: capErr.Error()}, http.StatusForbidden)
	case errors.As(err, &cdErr):
		retrySec := max(int64(math.Ceil(cdErr.RetryAfter.Seconds())), minRetryAfterSeconds)

		w.Header().Set("Retry-After", strconv.FormatInt(retrySec, 10))
		_ = renderJSON(w, claimResponse{
			Message:     cdErr.Error(),
			TxHash:      cdErr.TxHash,
			ExplorerURL: cdErr.ExplorerURL,
		}, http.StatusTooManyRequests)
	case errors.Is(err, faucet.ErrStoreUnavailable):
		_ = renderJSON(w, claimResponse{Message: http.StatusText(http.StatusServiceUnavailable)}, http.StatusServiceUnavailable)
	default:
		_ = renderJSON(w, claimResponse{Message: "Transaction failed, please try again later"}, http.StatusInternalServerError)
	}
}

func writeInternalDomainError(w http.ResponseWriter, err error) {
	var cdErr *faucet.CooldownError
	var capErr *faucet.BalanceCapError

	switch {
	case errors.Is(err, faucet.ErrInvalidAddress):
		_ = renderJSON(w, internalClaimResponse{Code: "invalid_address", Message: "Invalid wallet address"}, http.StatusBadRequest)
	case errors.Is(err, faucet.ErrForbiddenAddress):
		_ = renderJSON(w, internalClaimResponse{Code: "forbidden_address", Message: err.Error()}, http.StatusBadRequest)
	case errors.As(err, &capErr):
		_ = renderJSON(w, internalClaimResponse{Code: "balance_cap", Message: capErr.Error()}, http.StatusForbidden)
	case errors.As(err, &cdErr):
		retrySec := max(int64(math.Ceil(cdErr.RetryAfter.Seconds())), minRetryAfterSeconds)

		w.Header().Set("Retry-After", strconv.FormatInt(retrySec, 10))

		_ = renderJSON(w, internalClaimResponse{
			Code:              "cooldown",
			Message:           cdErr.Error(),
			TxHash:            cdErr.TxHash,
			ExplorerURL:       cdErr.ExplorerURL,
			RetryAfterSeconds: retrySec,
		}, http.StatusTooManyRequests)

	case errors.Is(err, faucet.ErrStoreUnavailable):
		_ = renderJSON(w, internalClaimResponse{
			Code:    "unavailable",
			Message: "Cooldown storage is temporarily unavailable",
		}, http.StatusServiceUnavailable)
	default:
		_ = renderJSON(w, internalClaimResponse{
			Code:    "transfer_failed",
			Message: "Transaction failed, please try again later",
		}, http.StatusInternalServerError)
	}
}
