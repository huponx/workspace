// Package appconfig is the environment configuration of the workspace service.
package appconfig

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/huponx/gocommon/config"
)

// Workspace is the configuration of the gRPC server. Every variable has the prefix WORKSPACE_ except the shared
// blocks of gocommon (HOST, PORT, LOG_*, POSTGRES_*, METRICS_ADDR).
type Workspace struct {
	config.Log
	config.Postgres
	// METRICS_ADDR serves /metrics for Prometheus (the shared gocommon metrics). Empty: no metrics.
	config.Metrics
	// GRPCTLS: the certificate workspace serves gRPC with and the CA it trusts when it dials identity or courier securely.
	config.GRPCTLS
	// Audit: where the events of this API are recorded (AUDIT_ADDR; empty switches auditing off).
	config.Audit

	Host            string        `env:"HOST" envDefault:"0.0.0.0"`
	Port            int           `env:"PORT" envDefault:"9090"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"15s"`

	// Issuer, JWKSURL and AuthAudience verify the tokens identity issues for this service.
	Issuer       string `env:"WORKSPACE_ISSUER,required"`
	JWKSURL      string `env:"WORKSPACE_JWKS_URL,required"`
	AuthAudience string `env:"WORKSPACE_AUTH_AUDIENCE" envDefault:"workspace"`

	// IdentityAddr is where the permissions of this service are registered (permissions.proto), as the service
	// itself (a client with the role service_registrar). Empty: not registered, a warning is logged.
	IdentityAddr           string        `env:"WORKSPACE_IDENTITY_ADDR"`
	IdentityInsecure       bool          `env:"WORKSPACE_IDENTITY_INSECURE" envDefault:"true"`
	IdentityAudience       string        `env:"WORKSPACE_IDENTITY_AUDIENCE" envDefault:"identity"`
	TokenURL               string        `env:"WORKSPACE_TOKEN_URL"`
	ClientID               string        `env:"WORKSPACE_CLIENT_ID"`
	ClientSecret           string        `env:"WORKSPACE_CLIENT_SECRET"`
	PermissionsSyncTimeout time.Duration `env:"PERMISSIONS_SYNC_TIMEOUT" envDefault:"2m"`

	// The e-mail of an invitation goes through courier (event workspace.invite). Without CourierTarget an invitation
	// with an e-mail is still created and bound to it, but nothing is sent: the link is shown to the inviter.
	CourierTarget    string `env:"WORKSPACE_COURIER_TARGET"`
	CourierTokenFile string `env:"WORKSPACE_COURIER_TOKEN_FILE"`
	CourierInsecure  bool   `env:"WORKSPACE_COURIER_INSECURE" envDefault:"true"`

	// The billing service, asked whether a member who leaves still owns shared bills or templates (guard of
	// RemoveMember/LeaveWorkspace, reason bills_must_transfer). Optional: empty BillingAddr switches the guard off; the
	// guard fails open when billing cannot be reached. The call is made as this service (client WORKSPACE_CLIENT_ID,
	// token exchange for the audience BillingAudience, role billing_member_reader), so WORKSPACE_TOKEN_URL, CLIENT_ID and
	// CLIENT_SECRET are needed as for the identity dial.
	BillingAddr     string `env:"WORKSPACE_BILLING_ADDR"`
	BillingInsecure bool   `env:"WORKSPACE_BILLING_INSECURE" envDefault:"true"`
	BillingAudience string `env:"WORKSPACE_BILLING_AUDIENCE" envDefault:"billing"`

	// The services that clear their data when a personal workspace is reset (ResetWorkspace): finance, billing (the
	// BillingAddr above) and integration. Optional, but a reset is refused while one of the three is not set, so that it
	// never clears only a part. Called as this service (token exchange for the audience, roles
	// finance_workspace_resetter, billing_workspace_resetter and integration_workspace_resetter).
	FinanceAddr     string `env:"WORKSPACE_FINANCE_ADDR"`
	FinanceInsecure bool   `env:"WORKSPACE_FINANCE_INSECURE" envDefault:"true"`
	FinanceAudience string `env:"WORKSPACE_FINANCE_AUDIENCE" envDefault:"finance"`

	IntegrationAddr     string `env:"WORKSPACE_INTEGRATION_ADDR"`
	IntegrationInsecure bool   `env:"WORKSPACE_INTEGRATION_INSECURE" envDefault:"true"`
	IntegrationAudience string `env:"WORKSPACE_INTEGRATION_AUDIENCE" envDefault:"integration"`

	// WebOrigin is the origin of the web app the invitation link points to ({origin}/join/<token>).
	WebOrigin string `env:"WORKSPACE_WEB_ORIGIN,required"`
	// InviteTTL is how long an invitation can be accepted.
	InviteTTL time.Duration `env:"WORKSPACE_INVITE_TTL" envDefault:"168h"`
	// MaxFamilies is the most family workspaces a user can be in.
	MaxFamilies int `env:"WORKSPACE_MAX_FAMILIES" envDefault:"10"`
	// MaxMembers is the most members of a family workspace.
	MaxMembers int `env:"WORKSPACE_MAX_MEMBERS" envDefault:"20"`
	// InvitesPerDay is the most invitations a workspace can create in 24 hours (e-mail and links).
	InvitesPerDay int `env:"WORKSPACE_INVITES_PER_DAY" envDefault:"30"`

	// InviteRetention is how long an invitation that is over (used, revoked or expired) is kept before the background
	// job deletes it; InvitePurgeEvery is how often that job runs.
	InviteRetention  time.Duration `env:"WORKSPACE_INVITE_RETENTION" envDefault:"720h"`
	InvitePurgeEvery time.Duration `env:"WORKSPACE_INVITE_PURGE_EVERY" envDefault:"6h"`

	// IdentityCacheTTL is how long the e-mail and the name of a user read from identity are cached.
	IdentityCacheTTL time.Duration `env:"WORKSPACE_IDENTITY_CACHE_TTL" envDefault:"30s"`
	// UserPurgeEvery is how often the job that removes what the service keeps of deleted accounts runs (needs
	// WORKSPACE_IDENTITY_ADDR and the role identity_user_purger; "workspace" must be in IDENTITY_PURGE_SERVICES of identity).
	UserPurgeEvery time.Duration `env:"WORKSPACE_USER_PURGE_EVERY" envDefault:"10m"`
}

// Addr is the gRPC listen address.
func (c Workspace) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

// IsLocal reports a local development run (reflection on, http JWKS allowed).
func (c Workspace) IsLocal() bool { return strings.EqualFold(c.Env, "local") }

// Validate rejects settings that would start the service unsafely or uselessly.
func (c Workspace) Validate() error {
	if err := config.ValidatePort(c.Port); err != nil {
		return err
	}
	if strings.TrimSpace(c.AuthAudience) == "" {
		return fmt.Errorf("WORKSPACE_AUTH_AUDIENCE must not be blank")
	}
	if !c.IsLocal() && !strings.HasPrefix(c.Issuer, "https://") {
		return fmt.Errorf("WORKSPACE_ISSUER must be https outside ENV=local")
	}
	if u, err := url.Parse(c.JWKSURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("WORKSPACE_JWKS_URL must be an http(s) URL, got %q", c.JWKSURL)
	}
	if u, err := url.Parse(c.WebOrigin); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" && u.Path != "/" {
		return fmt.Errorf("WORKSPACE_WEB_ORIGIN must be an origin like https://money.example.com, got %q", c.WebOrigin)
	}
	if !c.IsLocal() && !strings.HasPrefix(c.WebOrigin, "https://") {
		return fmt.Errorf("WORKSPACE_WEB_ORIGIN must be https outside ENV=local")
	}
	if c.IdentityAddr != "" {
		if strings.TrimSpace(c.IdentityAudience) == "" || strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" {
			return fmt.Errorf("WORKSPACE_IDENTITY_ADDR needs WORKSPACE_CLIENT_ID, WORKSPACE_CLIENT_SECRET and WORKSPACE_IDENTITY_AUDIENCE")
		}
		if u, err := url.Parse(c.TokenURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("WORKSPACE_TOKEN_URL must be an http(s) URL, got %q", c.TokenURL)
		}
	}
	if c.BillingAddr != "" {
		if strings.TrimSpace(c.BillingAudience) == "" || strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" {
			return fmt.Errorf("WORKSPACE_BILLING_ADDR needs WORKSPACE_CLIENT_ID, WORKSPACE_CLIENT_SECRET and WORKSPACE_BILLING_AUDIENCE")
		}
		if u, err := url.Parse(c.TokenURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("WORKSPACE_TOKEN_URL must be an http(s) URL, got %q", c.TokenURL)
		}
	}
	for _, d := range []struct{ name, addr, audience string }{
		{"FINANCE", c.FinanceAddr, c.FinanceAudience}, {"INTEGRATION", c.IntegrationAddr, c.IntegrationAudience},
	} {
		if d.addr == "" {
			continue
		}
		if strings.TrimSpace(d.audience) == "" || strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" {
			return fmt.Errorf("WORKSPACE_%s_ADDR needs WORKSPACE_CLIENT_ID, WORKSPACE_CLIENT_SECRET and WORKSPACE_%s_AUDIENCE", d.name, d.name)
		}
		if u, err := url.Parse(c.TokenURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("WORKSPACE_TOKEN_URL must be an http(s) URL, got %q", c.TokenURL)
		}
	}
	if c.InviteTTL < time.Hour || c.InviteTTL > 30*24*time.Hour {
		return fmt.Errorf("WORKSPACE_INVITE_TTL must be between 1h and 720h")
	}
	if c.MaxFamilies < 1 || c.MaxFamilies > 100 {
		return fmt.Errorf("WORKSPACE_MAX_FAMILIES must be between 1 and 100")
	}
	if c.MaxMembers < 2 || c.MaxMembers > 200 {
		return fmt.Errorf("WORKSPACE_MAX_MEMBERS must be between 2 and 200")
	}
	if c.InvitesPerDay < 1 || c.InvitesPerDay > 1000 {
		return fmt.Errorf("WORKSPACE_INVITES_PER_DAY must be between 1 and 1000")
	}
	if c.InviteRetention < 24*time.Hour {
		return fmt.Errorf("WORKSPACE_INVITE_RETENTION must be at least 24h, got %s", c.InviteRetention)
	}
	if c.InvitePurgeEvery < time.Minute {
		return fmt.Errorf("WORKSPACE_INVITE_PURGE_EVERY must be at least 1m, got %s", c.InvitePurgeEvery)
	}
	if c.UserPurgeEvery < time.Minute {
		return fmt.Errorf("WORKSPACE_USER_PURGE_EVERY must be at least 1m, got %s", c.UserPurgeEvery)
	}
	return nil
}

// Link is the URL of an invitation.
func (c Workspace) Link(token string) string {
	return strings.TrimRight(c.WebOrigin, "/") + "/join/" + token
}
