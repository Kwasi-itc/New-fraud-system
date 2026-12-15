package main

import (
	"context"
	"errors"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/auth-service/internal/oidcprovider"
	"github.com/Kwasi-itc/New-fraud-system/backend/auth-service/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		slog.Error("auth startup or shutdown failed", "error", err.Error())
		os.Exit(1)
	}
}
func run() error {
	defaultTenant, err := parseDefaultTenant(os.Getenv("AUTH_DEFAULT_TENANT_ID"))
	if err != nil {
		return err
	}
	if os.Getenv("DATABASE_URL") == "" {
		return errors.New("DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("invalid database configuration")
	}
	cfg.MaxConns = 5
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "3000"
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return errors.New("database unavailable")
	}
	defer db.Close()
	if os.Getenv("PLATFORM_JWT_ISSUER") == "" || os.Getenv("PLATFORM_JWT_AUDIENCE") == "" || os.Getenv("PLATFORM_JWT_KEY_ID") == "" {
		return errors.New("platform JWT settings required")
	}
	key, err := platform.SigningKey(os.Getenv("PLATFORM_JWT_PRIVATE_KEY_FILE"))
	if err != nil {
		return err
	}
	provider, err := oidcprovider.New(ctx, oidcprovider.FromEnvironment(os.Getenv))
	if err != nil {
		return err
	}
	verifier, err := auth.FromEnvironment()
	if err != nil {
		return err
	}
	tokenEndpoint := os.Getenv("AUTH_TOKEN_ENDPOINT_URL")
	if tokenEndpoint == "" {
		return errors.New("AUTH_TOKEN_ENDPOINT_URL is required")
	}
	if err := verifier.ValidatePlatformSigner(key, os.Getenv("PLATFORM_JWT_KEY_ID"), os.Getenv("PLATFORM_JWT_ISSUER"), os.Getenv("PLATFORM_JWT_AUDIENCE"), auth.ClientAudience); err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	app := platform.Server{Store: platform.Store{DB: db}, Provider: provider, Verifier: verifier, TokenEndpointURL: tokenEndpoint, Key: key, KeyID: os.Getenv("PLATFORM_JWT_KEY_ID"), Issuer: os.Getenv("PLATFORM_JWT_ISSUER"), Audience: os.Getenv("PLATFORM_JWT_AUDIENCE"), Logger: logger, DebugLoginErrors: os.Getenv("AUTH_DEBUG_LOGIN_ERRORS") == "true"}
	go app.Store.RunClientProofCleanup(ctx, logger)
	app.DefaultTenantID = defaultTenant
	if os.Getenv("AUTH_INVITATIONS_ENABLED") == "true" {
		mailer, e := platform.SMTPFromEnvironment(os.Getenv)
		if e != nil {
			return e
		}
		invitations, e := platform.NewInvitationsWithOptions(app.Store, provider.Issuer(), os.Getenv("AUTH_APP_ORIGIN"), os.Getenv("AUTH_INVITATION_KEY"), platform.InvitationOptions{
			LocalCapture: mailer.LocalCapture, AllowHTTPCapture: os.Getenv("AUTH_INVITATION_ALLOW_HTTP_CAPTURE") == "true",
		})
		if e != nil {
			return e
		}
		app.Invitations = invitations
		go invitations.RunDelivery(ctx, mailer)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8087"
	}
	server := &http.Server{Addr: ":" + port, Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	logger.Info("auth service started", "port", port)
	select {
	case err = <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("auth HTTP server failed")
		}
	case <-ctx.Done():
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(closeCtx)
}

func parseDefaultTenant(value string) (uuid.UUID, error) {
	if value == "" {
		return uuid.Nil, nil
	}
	tenant, err := uuid.Parse(value)
	if err != nil || tenant == uuid.Nil {
		return uuid.Nil, errors.New("AUTH_DEFAULT_TENANT_ID must be a nonzero tenant UUID")
	}
	return tenant, nil
}
