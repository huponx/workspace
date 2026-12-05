package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huponx/gocommon/auditclient"
	"github.com/huponx/gocommon/billingclient"
	"github.com/huponx/gocommon/config"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/grpcclient"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/integrationclient"
	"github.com/huponx/gocommon/jwtx"
	"github.com/huponx/gocommon/logging"
	gometrics "github.com/huponx/gocommon/metrics"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/permsync"
	"github.com/huponx/gocommon/tlsconfig"
	"github.com/huponx/gocommon/tokenexchange"
	identityv1 "github.com/huponx/protogen/go/identity/v1"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"github.com/huponx/workspace/internal/appconfig"
	"github.com/huponx/workspace/internal/audit"
	"github.com/huponx/workspace/internal/jobs"
	"github.com/huponx/workspace/internal/mailer"
	"github.com/huponx/workspace/internal/service"
	"github.com/huponx/workspace/internal/store"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func main() {
	cfg := config.MustLoad[appconfig.Workspace]()
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	log, err := logging.New(logging.Config{Level: cfg.Level, Encoding: cfg.Encoding, Service: serviceName(cfg.Service), Env: cfg.Env})
	if err != nil {
		panic(err)
	}
	defer logging.Sync(log)

	reg := gometrics.NewRegistry()
	rpc := gometrics.NewRPC(reg)
	defer gometrics.Serve(cfg.MetricsAddr, reg, log)()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.New(ctx, cfg.Postgres.URL())
	if err != nil {
		log.Fatal("postgres", zap.Error(err))
	}
	defer st.Close()

	// gRPC API: the JWTs identity issues for this service (aud workspace), exchanged by gatekeeper or by an app service
	jwksClient, err := tlsconfig.HTTPClientForURL(cfg.JWKSURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("jwks tls", zap.Error(err))
	}
	keys, err := jwtx.NewRemoteKeySet(jwtx.RemoteKeySetConfig{URL: cfg.JWKSURL, HTTPClient: jwksClient})
	if err != nil {
		log.Fatal("jwks", zap.Error(err))
	}
	verifier, err := jwtx.NewVerifier(jwtx.VerifierConfig{Issuer: cfg.Issuer, Audience: cfg.AuthAudience, Keys: keys})
	if err != nil {
		log.Fatal("jwt verifier", zap.Error(err))
	}

	// Audit: the interceptor sees every call after authentication and before the check of permissions, so a refused
	// call is recorded too. The emitter is connected below, once the token client exists.
	auditSwitch := &auditclient.Switch{}
	grpcOpts := []grpcserver.Option{
		grpcserver.WithAfterAuthUnary(auditclient.Interceptor{Rules: audit.Rules, Emitter: auditSwitch}.Unary()),
		grpcserver.WithLogger(log),
		grpcserver.WithMetrics(rpc),
		grpcserver.WithReflection(cfg.IsLocal()),
		grpcserver.WithJWTAuth(verifier),
		grpcserver.WithMethodPermissions(service.Permissions),
	}
	if t := cfg.ServerTLS(); t.Enabled() {
		tc, err := tlsconfig.Server(t)
		if err != nil {
			log.Fatal("grpc tls", zap.Error(err))
		}
		grpcOpts = append(grpcOpts, grpcserver.WithTLS(tc))
		log.Info("grpc serves TLS", zap.String("cert", t.CertFile))
	}
	srv := grpcserver.New(grpcOpts...)

	var mail service.Mailer
	if cfg.CourierTarget != "" {
		client, closeCourier, err := notifyclient.Dial(ctx, notifyclient.DialConfig{
			Target: cfg.CourierTarget, TokenFile: cfg.CourierTokenFile, Timeout: 10 * time.Second,
			Secure: !cfg.CourierInsecure, TLS: cfg.ClientTLS(), Logger: log,
		})
		if err != nil {
			log.Fatal("courier", zap.Error(err))
		}
		defer closeCourier()
		mail = &mailer.Courier{Client: client, Log: log}
	} else {
		log.Warn("WORKSPACE_COURIER_TARGET is not set: invitations with an e-mail are created but not sent")
	}

	svc := service.New(st, service.Config{
		Link: cfg.Link, InviteTTL: cfg.InviteTTL, MaxFamilies: cfg.MaxFamilies, MaxMembers: cfg.MaxMembers, InvitesPerDay: cfg.InvitesPerDay,
	}, mail)
	workspacev1.RegisterWorkspaceServiceServer(srv.GRPC, svc)

	var registrar permsync.Registrar
	// The exchange client of this service: it signs in as workspace-dev to call identity (permissions) and billing (guard).
	var exch *tokenexchange.Client
	if cfg.IdentityAddr != "" || cfg.BillingAddr != "" || cfg.FinanceAddr != "" || cfg.IntegrationAddr != "" || cfg.AuditAddr != "" {
		tokenClient, err := tlsconfig.HTTPClientForURL(cfg.TokenURL, cfg.ClientTLS(), 5*time.Second)
		if err != nil {
			log.Fatal("token endpoint tls", zap.Error(err))
		}
		exch, err = tokenexchange.New(tokenexchange.Config{TokenURL: cfg.TokenURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, HTTPClient: tokenClient})
		if err != nil {
			log.Fatal("token exchange", zap.Error(err))
		}
	}
	{
		var tokens grpcclient.TokenProvider
		if exch != nil {
			tokens = exch
		}
		em, closeAudit, err := auditclient.Connect(ctx, auditclient.ConnectConfig{
			Addr: cfg.AuditAddr, Audience: cfg.AuditAudience, Insecure: cfg.AuditInsecure, TLS: cfg.ClientTLS(),
			Tokens: tokens, Client: auditclient.Config{Service: "workspace", Registerer: reg}, Logger: log, Pool: st.Pool(),
		})
		if err != nil {
			log.Fatal("audit client", zap.Error(err))
		}
		defer closeAudit()
		auditSwitch.Set(em)
		if cfg.AuditAddr == "" {
			log.Warn("AUDIT_ADDR is not set: the actions of the workspace API are not recorded in the audit log")
		}
	}
	var purger identityclient.Purger
	if cfg.IdentityAddr != "" {
		// the permissions of this service: identity, called as the service itself
		regConn, err := grpcclient.Dial(ctx, cfg.IdentityAddr, append(identityTLS(cfg),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IdentityInsecure),
			grpcclient.WithServiceToken(exch, cfg.IdentityAudience))...)
		if err != nil {
			log.Fatal("identity client", zap.Error(err))
		}
		defer regConn.Close()
		registrar = identityv1.NewIdentityServiceClient(regConn)
		// the users behind the members and the limits (role user_directory) and the purge of deleted accounts
		// (role identity_user_purger), through the same connection
		svc.WithIdentity(identityclient.New(regConn, cfg.IdentityCacheTTL))
		purger = identityclient.NewPurgeClient(regConn)
	}
	// Optional guard: a member who still owns shared bills or templates cannot leave or be removed (bills_must_transfer).
	// Fail-open: without billing (or when it fails) the member leaves and a warning is logged.
	if cfg.BillingAddr != "" {
		billingConn, err := grpcclient.Dial(ctx, cfg.BillingAddr, append(clientTLS(cfg.BillingInsecure, cfg),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.BillingInsecure),
			grpcclient.WithServiceToken(exch, cfg.BillingAudience))...)
		if err != nil {
			log.Fatal("billing client", zap.Error(err))
		}
		defer billingConn.Close()
		svc.WithBilling(billingclient.New(billingConn), log)
		svc.WithBillingReset(billingclient.NewResetClient(billingConn))
	} else {
		log.Warn("WORKSPACE_BILLING_ADDR is not set: members who own shared bills may leave a workspace, and a personal workspace cannot be reset")
	}
	// Finance and integration: only the reset of a personal workspace calls them (ResetWorkspace is refused without them).
	if cfg.FinanceAddr != "" {
		financeConn, err := grpcclient.Dial(ctx, cfg.FinanceAddr, append(clientTLS(cfg.FinanceInsecure, cfg),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.FinanceInsecure),
			grpcclient.WithServiceToken(exch, cfg.FinanceAudience))...)
		if err != nil {
			log.Fatal("finance client", zap.Error(err))
		}
		defer financeConn.Close()
		svc.WithFinance(financeclient.NewResetClient(financeConn))
	} else {
		log.Warn("WORKSPACE_FINANCE_ADDR is not set: a personal workspace cannot be reset")
	}
	if cfg.IntegrationAddr != "" {
		integrationConn, err := grpcclient.Dial(ctx, cfg.IntegrationAddr, append(clientTLS(cfg.IntegrationInsecure, cfg),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IntegrationInsecure),
			grpcclient.WithServiceToken(exch, cfg.IntegrationAudience))...)
		if err != nil {
			log.Fatal("integration client", zap.Error(err))
		}
		defer integrationConn.Close()
		svc.WithIntegration(integrationclient.NewResetClient(integrationConn))
	} else {
		log.Warn("WORKSPACE_INTEGRATION_ADDR is not set: a personal workspace cannot be reset")
	}

	lis, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		log.Fatal("listen", zap.Error(err), zap.String("addr", cfg.Addr()))
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("workspace grpc listening", zap.String("addr", cfg.Addr()))
		errCh <- srv.GRPC.Serve(lis)
	}()

	// Not ready until identity has the permissions of this service (see dictionary for the reasoning).
	if registrar != nil {
		srv.SetServing("", false)
		if err := permsync.RegisterWithRetry(ctx, log, registrar, "workspace", cfg.PermissionsSyncTimeout,
			workspacev1.File_workspace_v1_permissions_proto); err != nil {
			if ctx.Err() == nil {
				log.Error("permission sync", zap.Error(err))
				os.Exit(1)
			}
		}
		srv.SetServing("", true)
	} else {
		log.Warn("WORKSPACE_IDENTITY_ADDR is not set: the permissions of the workspace service are not registered with identity")
	}

	// The periodic jobs run inside the API (no separate worker): they are idempotent, so every replica may run them.
	list := []jobs.Job{
		{Name: "purge-invites", Every: cfg.InvitePurgeEvery, Run: func(ctx context.Context) (int64, error) { return st.PurgeInvites(ctx, cfg.InviteRetention) }},
	}
	if purger != nil {
		list = append(list, jobs.Job{Name: "purge-deleted-users", Every: cfg.UserPurgeEvery, Run: func(ctx context.Context) (int64, error) {
			return svc.PurgeDeletedUsers(ctx, purger, 100, 10)
		}})
	} else {
		log.Warn("WORKSPACE_IDENTITY_ADDR is not set: the e-mail and the name of members are not shown, and the data of deleted accounts is not purged")
	}
	loops := make(chan struct{})
	go func() { jobs.Run(ctx, log, list...); close(loops) }()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("serve", zap.Error(err))
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	srv.Stop(shutCtx)
	select {
	case <-loops:
	case <-shutCtx.Done():
		log.Warn("the jobs did not stop in time")
	}
}

func serviceName(name string) string {
	if name == "" || name == "app" {
		return "workspace"
	}
	return name
}

// identityTLS is the TLS option of the identity dial, none while WORKSPACE_IDENTITY_INSECURE is true.
func identityTLS(cfg appconfig.Workspace) []grpcclient.Option {
	return clientTLS(cfg.IdentityInsecure, cfg)
}

// clientTLS is the TLS option of a dial, none while the matching *_INSECURE variable is true.
func clientTLS(insecure bool, cfg appconfig.Workspace) []grpcclient.Option {
	if insecure {
		return nil
	}
	return []grpcclient.Option{grpcclient.WithTLSFiles(cfg.ClientTLS())}
}
