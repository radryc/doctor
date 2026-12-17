package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/appobs"
	"github.com/radryc/doctor/internal/auth"
	"github.com/radryc/doctor/internal/config"
	costpkg "github.com/radryc/doctor/internal/cost"
	"github.com/radryc/doctor/internal/dashboards"
	"github.com/radryc/doctor/internal/federation"
	"github.com/radryc/doctor/internal/netguard"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/query"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/ruler"
	"github.com/radryc/doctor/internal/rum"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	gcpstore "github.com/radryc/doctor/internal/store/gcp"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
	"github.com/radryc/doctor/internal/telemetry"
	"github.com/radryc/doctor/internal/tlsconfig"
	"github.com/radryc/monofs/pkg/authz"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg := config.LoadQuery("doctor-query")
	tlsEnv, err := tlsconfig.Load()
	if err != nil {
		log.Fatalf("load STRATA_TLS_* configuration: %v", err)
	}
	telemetryCfg, err := telemetry.LoadConfig("doctor-query")
	if err != nil {
		log.Fatal(err)
	}
	telemetryHandle, err := telemetry.Setup(ctx, telemetryCfg)
	if err != nil {
		log.Fatal(err)
	}
	if telemetryHandle.Enabled() {
		log.SetOutput(io.MultiWriter(os.Stderr, telemetry.NewStdLogWriter("doctor.stdlog")))
		telemetry.EmitInfo(ctx, "doctor.query", "doctor query telemetry enabled")
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := telemetryHandle.Shutdown(shutdownCtx); err != nil {
				log.Printf("shutdown telemetry: %v", err)
			}
		}()
	}
	heartbeatHandle, err := telemetry.RegisterComponentHeartbeat("doctor.query")
	if err != nil {
		log.Fatal(err)
	}
	if heartbeatHandle != nil {
		defer func() {
			if err := heartbeatHandle.Unregister(); err != nil {
				log.Printf("unregister query heartbeat metrics: %v", err)
			}
		}()
	}

	if cfg.MonoFSLogEngineAddr == "" {
		log.Fatal("DOCTOR_MONOFS_LOGENGINE_ADDR is required (logengine is the only supported storage backend)")
	}

	leClient, err := monofsstore.NewLogEngineClientWithToken(ctx, cfg.MonoFSLogEngineAddr, cfg.MonoFSToken)
	if err != nil {
		log.Fatalf("connect to monofs logengine at %s: %v", cfg.MonoFSLogEngineAddr, err)
	}
	defer leClient.Close()
	telemetryEngine := ""
	if engine, err := leClient.TelemetryEngine(ctx); err != nil {
		log.Printf("could not detect MonoFS telemetry engine: %v", err)
	} else {
		telemetryEngine = engine
		log.Printf("MonoFS telemetry engine: %s", engine)
	}
	log.Printf("using monofs logengine backend at %s", cfg.MonoFSLogEngineAddr)

	svc := query.NewServiceLogEngine(leClient, cfg.DefaultTenant)
	svc.SetTraceDiscoveryCacheTTL(cfg.TraceDiscoveryCacheTTL)
	svc.SetTraceDiscoveryWindow(cfg.TraceDiscoveryWindow)
	svc.SetTenantHeader(cfg.TenantHeader)
	svc.SetGuardianURL(cfg.GuardianURL)
	svc.SetGuardianAPIURL(cfg.GuardianAPIURL)
	svc.SetDefaultPartition(cfg.DefaultPartition)
	svc.SetRulesURL(cfg.RulesURL)
	svc.SetRulesToken(cfg.RulesAPIToken)
	svc.SetRulesIdentitySecret(cfg.InternalIdentitySecret)
	if strings.TrimSpace(cfg.RulesURL) != "" && strings.TrimSpace(cfg.RulesAPIToken) == "" {
		log.Printf("rules proxy is configured without DOCTOR_RULES_API_TOKEN; doctor-rules requires it and proxy requests will fail")
	}
	if strings.TrimSpace(cfg.RulesURL) != "" {
		log.Printf("recording rules UI enabled via %s", cfg.RulesURL)
	}
	svc.SetSentinelURL(cfg.SentinelURL)
	svc.SetSentinelToken(cfg.SentinelServiceToken)
	svc.SetSentinelIdentitySecret(cfg.SentinelIdentitySecret)
	svc.SetOnCallURL(cfg.OnCallURL)
	svc.SetOnCallToken(cfg.OnCallServiceToken)
	if strings.TrimSpace(cfg.OnCallURL) != "" {
		log.Printf("on-call UI enabled via %s", cfg.OnCallURL)
	}
	if strings.TrimSpace(cfg.SentinelURL) != "" {
		log.Printf("sentinel UI enabled via %s", cfg.SentinelURL)
		if strings.TrimSpace(cfg.SentinelServiceToken) == "" {
			log.Printf("sentinel proxy is configured without DOCTOR_SENTINEL_SERVICE_TOKEN; sentinel rejects unsigned callers when its service token is set")
		}
		if strings.TrimSpace(cfg.SentinelIdentitySecret) == "" {
			log.Printf("sentinel proxy is configured without DOCTOR_SENTINEL_IDENTITY_SECRET; per-user identity forwarding is disabled and unsigned requests will fail closed")
		}
	}

	// Shared CAS file store: MonoFS when a token is set, in-memory fallback for
	// local dev. Dashboards, recording rules and the federation catalog share
	// the same file-store implementation.
	var sharedFS ruler.FileStore
	{
		if strings.TrimSpace(cfg.MonoFSFileToken) != "" {
			dashClient, err := monofsstore.NewGRPCClient(ctx, monofsstore.ClientConfig{
				RouterAddr:  cfg.MonoFSLogEngineAddr,
				ClientID:    cfg.MonoFSClientID,
				Token:       cfg.MonoFSFileToken,
				PrincipalID: "doctor-query",
				Role:        "doctor",
				Writable:    true,
			})
			if err != nil {
				log.Fatalf("dashboards: connect MonoFS file store: %v", err)
			}
			defer dashClient.Close()
			sharedFS = dashClient
			log.Printf("file store: using MonoFS at %s", cfg.MonoFSLogEngineAddr)
		} else {
			sharedFS = ruler.NewMemoryStore()
			log.Printf("file store: DOCTOR_MONOFS_TOKEN unset — using in-memory store")
		}
		dashStore := dashboards.NewStore(sharedFS, cfg.MonoFSFileToken, cfg.DashboardsStoreRoot)
		svc.SetDashboardStore(dashStore)
		svc.SetErrorStore(appobs.NewStore(sharedFS, cfg.MonoFSFileToken, "doctor/v1/errors"))
		svc.SetCostStore(costpkg.NewStore(sharedFS, cfg.MonoFSFileToken, "doctor/v1/cost"))
		svc.SetProfileStore(appobs.NewProfileStore(sharedFS, cfg.MonoFSFileToken, "doctor/v1/profiles"))
		if cfg.RUMEnabled {
			rumStore := rum.NewStore(sharedFS, cfg.MonoFSFileToken, cfg.RUMStoreRoot)
			rumStore.RetentionDays = cfg.RUMRetentionDays
			svc.SetRUM(rumStore, rum.Policy{AllowedOrigins: cfg.RUMAllowedOrigins}, rum.NewLimiter(cfg.RUMRatePerMinute, time.Minute))
		}
		go svc.CostMetricsLoop(ctx)
	}

	// Repo-managed access policy: filter logs and traces per partition. The
	// gate is nil (feature disabled) unless a policy URL or file is set.
	policyGate := access.NewPolicyGate(access.PolicyOptions{
		URL:            cfg.AccessPolicyURL,
		File:           cfg.AccessPolicyFile,
		Token:          cfg.AccessPolicyToken,
		Interval:       cfg.AccessPolicyInterval,
		Enforce:        strings.EqualFold(strings.TrimSpace(cfg.AccessMode), "enforce"),
		MetricsEnforce: strings.EqualFold(strings.TrimSpace(cfg.MetricsACL), "enforce"),
		Logger:         log.Default(),
	})
	metricsEnforce := strings.EqualFold(strings.TrimSpace(cfg.MetricsACL), "enforce")
	if policyGate != nil {
		go policyGate.Run(ctx)
		svc.SetPolicyGate(policyGate)
		log.Printf("access policy enabled (url=%q file=%q enforce=%v metrics=%q)",
			cfg.AccessPolicyURL, cfg.AccessPolicyFile, policyGate.Enforced(), cfg.MetricsACL)
	} else if metricsEnforce {
		// Enforce without a policy source: there is no grant to evaluate, so
		// the legacy "everything is visible" path is closed.
		svc.SetMetricsDenyAll(true)
		log.Printf("metrics ACL enforce without a policy source: denying all metrics reads")
	}
	operationalAuthz := access.NewOperationalAuthorizer(access.OperationalOptions{
		Gate:              policyGate,
		AdminGroups:       cfg.AccessAdminGroups,
		OperatorGroups:    cfg.AccessOperatorGroups,
		AllowUnrestricted: cfg.AccessAllowUnrestricted,
	})
	svc.SetOperationalAuthorizer(operationalAuthz)
	svc.SetMetricsToken(cfg.MetricsToken)
	if cfg.AccessAllowUnrestricted {
		log.Printf("WARNING: DOCTOR_ACCESS_ALLOW_UNRESTRICTED=true: operational authorization is disabled (development only)")
	}

	federationTokens, tokenSource := buildFederationTokenResolver(cfg, sharedFS)
	if federationTokens != nil {
		log.Printf("federation token resolver enabled: %s", tokenSource)
	}

	var (
		awsClient         proxy.AWSClient
		gcpClient         proxy.GCPClient
		awsBackendEnabled bool
		awsFederated      bool
		gcpFederated      bool
	)
	switch {
	case cfg.FederationEnabled:
		catalog, source, catalogStore, catalogErr := loadFederationCatalog(ctx, cfg, sharedFS)
		if catalogErr != nil {
			if errors.Is(catalogErr, federation.ErrSnapshotNotFound) && cfg.AWSEnabled && cfg.AWSBackendURL != "" {
				log.Printf("federation catalog not found (%v); falling back to legacy single AWS backend %s", catalogErr, cfg.AWSBackendURL)
				legacy := awsstore.NewClient(cfg.AWSBackendURL, cfg.AWSBackendToken)
				awsClient = legacy
				awsBackendEnabled = true
				svc.SetAWSBackend(legacy)
			} else {
				log.Fatalf("load federation catalog: %v", catalogErr)
			}
			break
		}
		opts := federation.Options{
			MaxFanout:            cfg.FederationMaxFanout,
			DiscoveryLimit:       cfg.FederationDiscoveryLimit,
			MaxInflight:          cfg.FederationMaxInflight,
			MaxConcurrentTargets: cfg.FederationMaxConcurrentTargets,
			MaxAttempts:          cfg.FederationMaxAttempts,
			ClientPoolMax:        cfg.FederationClientPoolMax,
			ClientIdleTTL:        cfg.FederationClientIdleTTL,
			BreakerThreshold:     cfg.FederationBreakerThreshold,
			BreakerCooldown:      cfg.FederationBreakerCooldown,
			MetadataTTL:          cfg.FederationMetadataTTL,
			Timeout:              cfg.FederationTimeout,
			StaleAfter:           cfg.FederationStaleAfter,
			Source:               source,
			TokenResolver:        federationTokens,
		}
		managers := make([]*federation.Manager, 0, 2)
		var awsManager, gcpManager *federation.Manager
		if awsCatalog := catalog.FilterProvider("aws"); awsCatalog != nil {
			awsManager = federation.NewManager(awsCatalog, opts)
			managers = append(managers, awsManager)
			awsBackendEnabled = true
			awsFederated = true
		}
		if gcpCatalog := catalog.FilterProvider("gcp"); gcpCatalog != nil {
			gcpManager = federation.NewManager(gcpCatalog, opts)
			managers = append(managers, gcpManager)
			gcpClient = federation.NewGCPClientAdapter(gcpManager)
			svc.SetGCPBackend(gcpClient)
			gcpFederated = true
		}
		if len(managers) == 0 {
			log.Fatalf("federation catalog has no aws or gcp targets")
		}
		awsClient = federation.NewMulti(awsManager, managers...)
		svc.SetAWSBackend(awsClient)
		svc.SetFederationHealth(func() map[string]any {
			out := make(map[string]any, len(managers))
			for _, manager := range managers {
				summary := manager.HealthSummary()
				if summary.Provider == "" {
					continue
				}
				out[summary.Provider] = map[string]any{
					"provider": summary.Provider,
					"total":    summary.Total,
					"open":     summary.Open,
					"healthy":  summary.Healthy,
				}
			}
			return out
		})

		catalogMetrics, metricsErr := federation.RegisterCatalogMetrics(managers[0])
		if metricsErr != nil {
			log.Printf("federation catalog metrics disabled: %v", metricsErr)
		} else {
			managers[0].SetMetrics(catalogMetrics)
			defer func() { _ = catalogMetrics.Unregister() }()
		}
		if catalogStore != nil && cfg.FederationReloadInterval > 0 {
			for idx, manager := range managers {
				provider := "gcp"
				if idx == 0 && awsManager != nil {
					provider = "aws"
				}
				reloader := federation.NewCatalogReloader(
					catalogStore,
					manager,
					federationReloadSource(cfg, source),
					cfg.FederationReloadInterval,
					log.Default(),
				)
				reloader.Filter = func(c *federation.Catalog) *federation.Catalog {
					return c.FilterProvider(provider)
				}
				if idx == 0 {
					reloader.Metrics = catalogMetrics
				}
				go reloader.Run(ctx)
			}
			log.Printf("federation catalog reload enabled every %s", cfg.FederationReloadInterval)
		}
		for _, manager := range managers {
			go manager.Run(ctx)
		}
		log.Printf("federation enabled with %d provider manager(s), %d target(s) from %s", len(managers), catalog.Len(), source)
	case cfg.AWSEnabled && cfg.AWSBackendURL != "":
		legacy := awsstore.NewClient(cfg.AWSBackendURL, cfg.AWSBackendToken)
		awsClient = legacy
		awsBackendEnabled = true
		svc.SetAWSBackend(legacy)
		log.Printf("aws federation enabled via %s (legacy single backend)", cfg.AWSBackendURL)
	}

	if cfg.GCPEnabled && cfg.GCPBackendURL != "" && gcpClient == nil {
		legacy := gcpstore.NewClient(cfg.GCPBackendURL, cfg.GCPBackendToken)
		gcpClient = legacy
		svc.SetGCPBackend(legacy)
		log.Printf("gcp federation enabled via %s (legacy single backend)", cfg.GCPBackendURL)
	}

	gate, authMiddleware, webAuth, revocations, cleanup, err := setupSecurity(ctx, cfg)
	if err != nil {
		log.Fatalf("setup security: %v", err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	// The router is the only query execution path. DOCTOR_PROXY_ENABLED now
	// controls only external registry discovery (static backends and Guardian
	// pushers); local storage and the AWS/GCP federation backends are always
	// registered so there is one merge/aggregation implementation.
	setupProxyRouter(ctx, cfg, svc, awsClient, awsBackendEnabled, awsFederated, gcpClient, gcpFederated, gate, telemetryEngine)
	if awsBackendEnabled {
		svc.SetAWSViaRouter(true)
	}
	if gcpClient != nil {
		svc.SetGCPViaRouter(true)
	}

	handler := svc.Handler()
	var quotaEngine *quota.Engine
	if cfg.Quota.Enabled {
		opts := quota.ProviderOptions{
			PolicyURL:   cfg.Quota.PolicyURL,
			PolicyToken: cfg.Quota.PolicyToken,
			Interval:    cfg.Quota.Interval,
			Defaults:    cfg.Quota.Defaults,
			Enforce:     cfg.Quota.Enforce,
			Logger:      log.Default(),
		}
		if policyGate != nil {
			// Share the access-policy loader so quotas and ACLs always agree on
			// one bundle version.
			opts.PolicyFunc = policyGate.CurrentPolicy
			opts.PolicyURL = ""
		}
		provider := quota.NewProvider(opts)
		go provider.Run(ctx)
		quotaEngine = quota.NewEngine(provider, cfg.Quota.Replicas, log.Default())
		svc.SetQuota(provider, quotaEngine)
		log.Printf("query quota enabled (policy=%q replicas=%d enforce=%v observe-first=%v ingest=%q)",
			cfg.Quota.PolicyURL, cfg.Quota.Replicas, cfg.Quota.Enforce, !cfg.Quota.Enforce, cfg.IngestURL)
	}
	// The rejected-series view and quota usage both read ingest state; wire it
	// even when quotas are disabled.
	svc.SetIngestUsage(cfg.IngestURL, cfg.IngestToken)
	// Request-level quota and policy gates run inside auth so identity is
	// available; record-level policy filtering lives in the backend decorator.
	// Quota is wrapped first so a policy denial is evaluated before admitting
	// the request to a quota bucket.
	if quotaEngine != nil {
		handler = quotaEngine.Middleware(handler)
	}
	if policyGate != nil {
		handler = policyGate.Middleware(handler)
	}
	handler = authMiddleware.Wrap(handler)
	tenantGuard := auth.NewTenantGuard(cfg.TenantHeader, cfg.DefaultTenant, cfg.AllowedTenants, cfg.SingleTenant)
	handler = tenantGuard.Wrap(handler)
	if len(cfg.AllowedTenants) > 0 || cfg.SingleTenant != "" {
		log.Printf("tenant guard enabled (single=%q allowed=%v)", cfg.SingleTenant, cfg.AllowedTenants)
	}
	if cfg.AccessTrustTenantHeader {
		trust := auth.NewTenantTrust(cfg.TenantHeader, log.Default())
		handler = trust.Wrap(handler)
		log.Printf("access: trusting %s header as machine identity tenant:<name> (group doctor:tenant)", cfg.TenantHeader)
	}
	if webAuth != nil {
		handler = webAuth.Handler(handler)
		if revocations != nil {
			handler = auth.LogoutRevocationMiddleware(revocations, "doctor_session", auth.LogoutPathFromRedirect(cfg.OIDCRedirectURL))(handler)
		}
	}

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	serverTLS, err := tlsEnv.ServerTLSHTTP(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		log.Fatalf("configure HTTP TLS: %v", err)
	}
	server.TLSConfig = serverTLS
	if serverTLS != nil {
		log.Printf("doctor-query HTTP TLS enabled (STRATA_TLS_MODE=%s, client certs=%v)",
			tlsEnv.Mode(), serverTLS.ClientAuth != tls.NoClientCert)
	}
	if telemetryHandle.Enabled() {
		server.Handler = otelhttp.NewHandler(server.Handler, "doctor-query-http")
	}
	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()
	var serveErr error
	if serverTLS != nil {
		// The certificate is supplied by TLSConfig (hot-reloading GetCertificate).
		serveErr = server.ListenAndServeTLS("", "")
	} else {
		serveErr = server.ListenAndServe()
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		log.Fatal(serveErr)
	}
}

// setupSecurity builds the authentication middleware and the access gate.
// It returns a cleanup function for resources that must be released at
// shutdown.
func setupSecurity(ctx context.Context, cfg config.QueryConfig) (*access.Gate, *auth.Middleware, *authz.WebAuthenticator, *auth.RevocationStore, func(), error) {
	authCfg := auth.Config{
		Issuer:          cfg.OIDCIssuer,
		Audience:        cfg.OIDCAudience,
		JWKSURL:         cfg.OIDCJWKSURL,
		ClientID:        cfg.OIDCClientID,
		ClientSecret:    cfg.OIDCClientSecret,
		RedirectURL:     cfg.OIDCRedirectURL,
		EndSessionURL:   cfg.OIDCEndSessionURL,
		AuthURL:         cfg.OIDCAuthURL,
		Scopes:          cfg.OIDCScopes,
		SessionDir:      cfg.SessionDir,
		BreakGlassToken: cfg.BreakGlassToken,
		Require:         cfg.AuthRequire,
		RequireLogin:    cfg.OIDCRequireLogin,
		ExemptPaths:     append(append([]string{}, cfg.AuthExemptPaths...), "/v1/rum/ingest", "/rum.js"),
	}
	verifier, err := auth.NewVerifier(authCfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	revocations, err := auth.NewRevocationStore(auth.SessionRevocationFile(cfg.SessionDir))
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if verifier != nil {
		verifier = auth.NewRevokingVerifier(verifier, revocations)
		log.Printf("authentication enabled (issuer=%q require=%v)", cfg.OIDCIssuer, cfg.AuthRequire)
	} else {
		log.Printf("WARNING: authentication disabled; telemetry APIs (including /api/v1) are PUBLIC. " +
			"Set DOCTOR_OIDC_ISSUER/AUDIENCE or DOCTOR_BREAK_GLASS_TOKEN to require authentication")
	}
	middleware := auth.NewMiddleware(verifier, cfg.AuthRequire, authCfg.ExemptPaths, log.Default())
	middleware.SetMetricsToken(cfg.MetricsToken)

	webAuth, err := auth.NewWebAuthenticator(ctx, authCfg, verifier)
	if err != nil {
		if cfg.OIDCRequireLogin {
			return nil, nil, nil, nil, nil, fmt.Errorf("browser login is required but OIDC discovery failed: %w", err)
		}
		log.Printf("browser login disabled: %v", err)
		webAuth = nil
	} else if webAuth != nil {
		log.Printf("browser login enabled (client=%q)", cfg.OIDCClientID)
	}
	if webAuth == nil && cfg.OIDCRequireLogin {
		return nil, nil, nil, nil, nil, errors.New("DOCTOR_OIDC_REQUIRE_LOGIN is set but browser login is not configured (issuer, client id, client secret, and redirect URL are required)")
	}

	resolver, cleanup, err := buildAccessResolver(ctx, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}

	enforce := map[access.Signal]bool{}
	if strings.EqualFold(cfg.AccessMode, "enforce") {
		enforce[access.SignalLogs] = true
		enforce[access.SignalTraces] = true
	} else {
		enforce[access.SignalLogs] = cfg.AccessEnforceLogs
		enforce[access.SignalTraces] = cfg.AccessEnforceTraces
	}
	gate := access.NewGate(resolver, enforce, log.Default(), nil)
	log.Printf("access resolver=%s mode=%s enforceLogs=%v enforceTraces=%v",
		resolver.ResolverName(), cfg.AccessMode, enforce[access.SignalLogs], enforce[access.SignalTraces])
	return gate, middleware, webAuth, revocations, cleanup, nil
}

func buildAccessResolver(ctx context.Context, cfg config.QueryConfig) (access.Resolver, func(), error) {
	static := access.NewStatic(cfg.AccessStaticAllow, cfg.AccessStaticAllowGroups, cfg.AccessStaticDeny)
	ownersResolver := func() (access.Resolver, func(), error) {
		mapping, err := loadTeamMapping(cfg.AccessTeamMapping)
		if err != nil {
			return nil, nil, err
		}
		var source access.OwnersSource
		cleanup := func() {}
		if strings.TrimSpace(cfg.MonoFSFileToken) != "" {
			client, clientErr := monofsstore.NewGRPCClient(ctx, monofsstore.ClientConfig{
				RouterAddr: cfg.MonoFSLogEngineAddr,
				ClientID:   cfg.MonoFSClientID,
				Token:      cfg.MonoFSFileToken,
				Role:       "doctor",
			})
			if clientErr != nil {
				return nil, nil, clientErr
			}
			source = &access.MonoFSSource{Reader: client}
			cleanup = func() { _ = client.Close() }
		}
		return access.NewOwners(source, mapping, cfg.AccessOwnersRoot, cfg.AccessCacheTTL), cleanup, nil
	}

	switch strings.ToLower(strings.TrimSpace(cfg.AccessResolver)) {
	case "allow-all":
		return access.AllowAll{}, nil, nil
	case "static":
		return static, nil, nil
	case "chain":
		owners, cleanup, err := ownersResolver()
		if err != nil {
			return nil, nil, err
		}
		return access.NewChain(owners, static), cleanup, nil
	default:
		resolver, cleanup, err := ownersResolver()
		return resolver, cleanup, err
	}
}

func loadTeamMapping(raw string) (authz.TeamMapping, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	data, err := os.ReadFile(raw)
	if err != nil {
		data = []byte(raw)
	}
	return authz.ParseTeamMapping(data)
}

// setupProxyRouter wires the multi-backend registry and router: local MonoFS
// storage is always the "monofs" backend, AWS is registered with the legacy
// fallback policy, and additional backends come from the static file and
// Guardian discovery.
func setupProxyRouter(ctx context.Context, cfg config.QueryConfig, svc *query.Service, awsClient proxy.AWSClient, awsBackendEnabled, awsFederated bool, gcpClient proxy.GCPClient, gcpFederated bool, gate *access.Gate, telemetryEngine string) {
	urlPolicy := netguard.Policy{
		RequireHTTPS:  cfg.BackendRequireHTTPS,
		AllowLoopback: cfg.BackendAllowLoopback,
		AllowPrivate:  cfg.BackendAllowPrivate,
		AllowedHosts:  cfg.BackendAllowedHosts,
	}
	registries := make([]proxy.Registry, 0, 2)
	if cfg.ProxyEnabled {
		if cfg.ProxyBackendsFile != "" {
			static, err := proxy.NewStaticRegistry(proxy.StaticRegistryConfig{
				Path:      cfg.ProxyBackendsFile,
				Interval:  cfg.ProxyRegistryInterval,
				Logger:    log.Default(),
				URLPolicy: urlPolicy,
			})
			if err != nil {
				log.Fatalf("load proxy backends: %v", err)
			}
			registries = append(registries, static)
			go static.Run(ctx)
			log.Printf("proxy backends loaded from %s", cfg.ProxyBackendsFile)
		}
		if cfg.GuardianDiscoveryEnabled {
			if cfg.GuardianAPIURL == "" {
				log.Printf("guardian discovery enabled but DOCTOR_GUARDIAN_API_URL is unset; discovery disabled")
			} else {
				discovery := proxy.NewGuardianDiscovery(proxy.GuardianDiscoveryConfig{
					BaseURL:   cfg.GuardianAPIURL,
					Token:     cfg.GuardianToken,
					Interval:  cfg.GuardianDiscoveryInterval,
					URLPolicy: urlPolicy,
					Logger:    log.Default(),
				})
				registries = append(registries, discovery)
				go discovery.Run(ctx)
				log.Printf("guardian backend discovery enabled via %s", cfg.GuardianAPIURL)
			}
		}
	} else {
		log.Printf("proxy registry discovery disabled (DOCTOR_PROXY_ENABLED=false); local/AWS/GCP backends still use the router")
	}

	router := proxy.NewRouter(proxy.RouterConfig{
		MaxInflight:    cfg.ProxyMaxInflight,
		BackendTimeout: cfg.ProxyBackendTimeout,
		Logger:         log.Default(),
		Access:         gate,
	}, proxy.NewCompositeRegistry(registries...))

	localBackend := proxy.Backend{
		Name:    "monofs",
		Kind:    proxy.KindMonoFS,
		Engine:  telemetryEngine,
		Signals: []proxy.Signal{proxy.SignalMetrics, proxy.SignalLogs, proxy.SignalTraces},
		Policy:  proxy.PolicyAlways,
		Origin:  "local",
	}
	if err := router.Register(localBackend, proxy.Upstreams{
		Metrics: svc.LocalMetricsUpstream(),
		Logs:    svc.LocalLogsUpstream(),
		Traces:  svc.LocalTracesUpstream(),
	}); err != nil {
		log.Fatalf("register local proxy backend: %v", err)
	}
	if awsClient != nil && awsBackendEnabled {
		federated := awsFederated
		origin := "config"
		if federated {
			origin = "aws-federated"
		}
		awsBackend := proxy.Backend{
			Name:       "aws",
			Kind:       proxy.KindAWS,
			Signals:    []proxy.Signal{proxy.SignalMetrics, proxy.SignalLogs, proxy.SignalTraces},
			Policy:     proxy.PolicyFallback,
			OwnersPath: "/doctor/v1/endpoints/aws",
			Origin:     origin,
			Federated:  federated,
		}
		awsUpstream := svc.AWSUpstream()
		if err := router.Register(awsBackend, proxy.Upstreams{
			Metrics: awsUpstream,
			Logs:    awsUpstream,
			Traces:  awsUpstream,
		}); err != nil {
			log.Fatalf("register aws proxy backend: %v", err)
		}
	}
	if gcpClient != nil {
		origin := "config"
		if gcpFederated {
			origin = "gcp-federated"
		}
		gcpBackend := proxy.Backend{
			Name:       "gcp",
			Kind:       proxy.KindGCP,
			Signals:    []proxy.Signal{proxy.SignalMetrics, proxy.SignalLogs, proxy.SignalTraces},
			Policy:     proxy.PolicyFallback,
			OwnersPath: "/doctor/v1/endpoints/gcp",
			Origin:     origin,
			Federated:  gcpFederated,
		}
		gcpUpstream := svc.GCPUpstream()
		if err := router.Register(gcpBackend, proxy.Upstreams{
			Metrics: gcpUpstream,
			Logs:    gcpUpstream,
			Traces:  gcpUpstream,
		}); err != nil {
			log.Fatalf("register gcp proxy backend: %v", err)
		}
	}
	svc.SetProxyRouter(router)
	log.Printf("proxy router enabled (max inflight %d, backend timeout %s)", cfg.ProxyMaxInflight, cfg.ProxyBackendTimeout)
}

// buildFederationTokenResolver selects the token source for catalog targets.
// The default is Guardian (lazy, one pusher at a time), with a sharded MonoFS
// bundle as a fallback and env only for development/static catalogs.
func buildFederationTokenResolver(cfg config.QueryConfig, files ruler.FileStore) (federation.TokenResolver, string) {
	mode := strings.ToLower(strings.TrimSpace(cfg.FederationTokenResolver))
	if mode == "" {
		mode = "auto"
	}
	guardianToken := strings.TrimSpace(cfg.GuardianToken)
	if guardianToken == "" {
		guardianToken = strings.TrimSpace(cfg.AccessPolicyToken)
	}
	guardianURL := strings.TrimSpace(cfg.GuardianAPIURL)
	if guardianURL == "" {
		guardianURL = strings.TrimSpace(cfg.GuardianURL)
	}

	var guardian federation.TokenResolver
	if guardianURL != "" {
		guardian = federation.NewGuardianTokenResolver(federation.GuardianTokenResolverOptions{
			BaseURL:  guardianURL,
			Token:    guardianToken,
			CacheTTL: cfg.FederationTokenCacheTTL,
		})
	}
	var bundle federation.TokenResolver
	if files != nil && strings.TrimSpace(cfg.MonoFSFileToken) != "" {
		bundleResolver := federation.NewBundleTokenResolver(federation.BundleTokenResolverOptions{
			Files:      files,
			Root:       cfg.FederationTokenBundleRoot,
			Tenant:     cfg.FederationSnapshotTenant,
			ShardCount: cfg.FederationTokenShardCount,
			CacheTTL:   cfg.FederationTokenCacheTTL,
		})
		bundleResolver.Key = []byte(cfg.FederationTokenKey)
		bundle = bundleResolver
	}

	switch mode {
	case "none", "off", "disabled":
		return nil, "disabled"
	case "env":
		return federation.EnvTokenResolver{}, "env"
	case "guardian":
		if guardian == nil {
			log.Printf("federation token resolver: guardian requested but no Guardian API URL is configured")
			return nil, "guardian (unconfigured)"
		}
		return guardian, "guardian"
	case "bundle", "monofs":
		if bundle == nil {
			log.Printf("federation token resolver: bundle requested but MonoFS file store is not configured")
			return nil, "bundle (unconfigured)"
		}
		return bundle, "monofs bundle"
	case "auto":
		chain := federation.ChainTokenResolver{federation.EnvTokenResolver{}}
		sources := "env"
		if guardian != nil {
			chain = append(chain, guardian)
			sources += ",guardian"
		}
		if bundle != nil {
			chain = append(chain, bundle)
			sources += ",monofs-bundle"
		}
		return chain, sources
	default:
		log.Printf("federation token resolver: unknown mode %q, using auto", mode)
		chain := federation.ChainTokenResolver{federation.EnvTokenResolver{}}
		sources := "env"
		if guardian != nil {
			chain = append(chain, guardian)
			sources += ",guardian"
		}
		if bundle != nil {
			chain = append(chain, bundle)
			sources += ",monofs-bundle"
		}
		return chain, sources
	}
}

// loadFederationCatalog loads the catalog from the configured snapshot store.
// MonoFS is preferred when configured; a static file remains the bootstrap and
// local-development fallback.
func loadFederationCatalog(ctx context.Context, cfg config.QueryConfig, files ruler.FileStore) (*federation.Catalog, string, federation.SnapshotStore, error) {
	// AWS ECS deployments have no ConfigMap/volume in the first deployment
	// slice. Accept the same snapshot document inline so Doctor can run with
	// all desired state carried as an encrypted task-definition environment
	// value.
	if raw := strings.TrimSpace(cfg.FederationCatalogJSON); raw != "" {
		snapshot, err := federation.ParseSnapshot([]byte(raw))
		if err != nil {
			return nil, "", nil, fmt.Errorf("parse inline federation catalog: %w", err)
		}
		catalog, err := federation.NewCatalog(snapshot.Targets, snapshot.Version)
		if err != nil {
			return nil, "", nil, err
		}
		source := "inline"
		if version := strings.TrimSpace(snapshot.Version); version != "" {
			source += ":" + version
		}
		return catalog, source, nil, nil
	}

	storeName := strings.ToLower(strings.TrimSpace(cfg.FederationSnapshotStore))
	switch storeName {
	case "", "file":
		// Use the static file below.
	case "monofs":
		if files == nil || strings.TrimSpace(cfg.MonoFSFileToken) == "" {
			return nil, "", nil, fmt.Errorf("monofs federation snapshot store requires DOCTOR_MONOFS_TOKEN")
		}
		snapshotStore := federation.NewMonoFSSnapshotStore(
			files,
			cfg.MonoFSFileToken,
			cfg.FederationSnapshotRoot,
			cfg.FederationSnapshotTenant,
		)
		snapshotStore.ShardTargets = cfg.FederationSnapshotShardTargets
		snapshot, err := snapshotStore.Load(ctx)
		if err == nil {
			catalog, catalogErr := federation.NewCatalog(snapshot.Targets, snapshot.Version)
			return catalog, "monofs:" + snapshot.Version, snapshotStore, catalogErr
		}
		if !errors.Is(err, federation.ErrSnapshotNotFound) {
			return nil, "", nil, err
		}
		// No snapshot yet: fall through to the static bootstrap file.
	default:
		return nil, "", nil, fmt.Errorf("unknown DOCTOR_FEDERATION_SNAPSHOT_STORE %q", storeName)
	}

	if strings.TrimSpace(cfg.FederationCatalogFile) == "" {
		return nil, "", nil, federation.ErrSnapshotNotFound
	}
	snapshotStore := &federation.FileSnapshotStore{Path: cfg.FederationCatalogFile}
	snapshot, err := snapshotStore.Load(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	catalog, err := federation.NewCatalog(snapshot.Targets, snapshot.Version)
	if err != nil {
		return nil, "", nil, err
	}
	return catalog, cfg.FederationCatalogFile, snapshotStore, nil
}

func federationReloadSource(cfg config.QueryConfig, source string) string {
	if strings.HasPrefix(source, "monofs:") {
		return "monofs"
	}
	if strings.TrimSpace(cfg.FederationCatalogFile) != "" {
		return "file"
	}
	return "catalog"
}
