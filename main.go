package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/admin"
	"lyragate/internal/breaker"
	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/gwlog"
	"lyragate/internal/health"
	"lyragate/internal/oauth"
	"lyragate/internal/pacing"
	"lyragate/internal/pipeline"
	"lyragate/internal/quota"
	"lyragate/internal/refresher"
	"lyragate/internal/routes"
	"lyragate/internal/server"
	"lyragate/internal/stops"
	"lyragate/internal/store"
	"lyragate/internal/upstream"
	"lyragate/internal/validate"
	"lyragate/internal/variants"
)

var buildVersion = "0.1.0-phase0"

func main() {
	if len(os.Args) > 1 {
		if err := runCLI(os.Args[1:]); err != nil {
			gwlog.New(os.Stderr, nil).Error("cli command failed")
			os.Exit(1)
		}
		return
	}
	cfg, err := config.Load()
	if err != nil {
		gwlog.New(os.Stderr, nil).Error("configuration rejected")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, os.Stderr); err != nil {
		gwlog.New(os.Stderr, nil).Error("gateway lifecycle failed")
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	hashPath := cfg.AdminHashPath
	if hashPath == "" {
		hashPath = filepath.Join(cfg.StateDir, "admin.hash")
	}
	switch args[0] {
	case "set-password":
		pw := os.Getenv("AG_GATEWAY_ADMIN_PASSWORD")
		if len(args) > 1 && args[1] != "" {
			pw = args[1]
		}
		if pw == "" {
			fmt.Fprint(os.Stderr, "Enter new admin password: ")
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			pw = strings.TrimRight(line, "\r\n")
		}
		if err := admin.SetPassword(hashPath, pw); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "admin password updated")
		return nil
	case "set-admin-token":
		tok := ""
		if len(args) > 1 && args[1] != "" {
			tok = args[1]
		}
		outTok, err := admin.SetAdminToken(hashPath, tok)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, outTok)
		return nil
	default:
		return fmt.Errorf("unknown subcommand: %s", args[0])
	}
}

type application struct {
	store    *store.Store
	registry *accounts.Registry
	activity *gwlog.Activity
	log      *slog.Logger
	locked   bool
	lockErr  string
	stops    *stops.Controller
	breaker  *breaker.Controller
	catalog  *catalog.Catalog
	pacing   *pacing.Gate
	dedup    *pacing.DedupGuard
	orch     *pipeline.Orchestrator
	health   *health.Handler
	admin    *admin.Handler
	server   *server.Server
}

type assemblyOptions struct {
	upstreamBaseURL string
	oauthTokenURL   string
	userInfoURL     string
	clock           func() time.Time
}

func assemble(cfg config.Config, output io.Writer) (*application, error) {
	return assembleWith(cfg, output, assemblyOptions{})
}

func assembleWith(cfg config.Config, output io.Writer, opts assemblyOptions) (*application, error) {
	key := cfg.StoreKey.Bytes()
	defer clear(key)
	redactor := gwlog.NewRedactor(string(key), base64.StdEncoding.EncodeToString(key))
	app := &application{log: gwlog.New(output, redactor)}
	var err error
	app.store, err = store.Open(cfg.StorePath, key, store.WithMigration(1, accounts.MigrateV1ToV2))
	if err != nil || cfg.StoreKeyError != nil {
		app.locked = true
		app.lockErr = "store key missing, invalid, or store unreadable"
	} else {
		if err := app.store.Migrate(); err != nil {
			app.locked = true
			app.lockErr = "store migration failed"
		}
	}

	var docMu sync.Mutex
	doc := pipeline.Document{
		Mu: &docMu,
		Load: func() (json.RawMessage, error) {
			if app.locked {
				return nil, store.ErrLocked
			}
			return app.store.Load()
		},
		Save: func(next json.RawMessage) error {
			if app.locked {
				return store.ErrLocked
			}
			return app.store.Save(next)
		},
	}

	var raw []byte
	var document map[string]json.RawMessage
	if !app.locked {
		raw, err = app.store.Load()
		if err != nil {
			app.locked = true
			app.lockErr = "store load failed"
		}
	}
	var snapshot accounts.Snapshot
	if !app.locked && len(raw) != 0 {
		if json.Unmarshal(raw, &document) != nil || document == nil || json.Unmarshal(raw, &snapshot) != nil {
			app.locked = true
			app.lockErr = "store account snapshot invalid"
		}
	}
	if !app.locked {
		registerAccountSecrets(raw, redactor)
		app.registry, err = accounts.NewRegistry(snapshot, func(next accounts.Snapshot) error {
			encoded, err := json.Marshal(next)
			if err != nil {
				return errors.New("startup: account encoding failed")
			}
			var updates map[string]json.RawMessage
			if json.Unmarshal(encoded, &updates) != nil {
				return errors.New("startup: account encoding failed")
			}
			registerAccountSecrets(encoded, redactor)
			return doc.Merge(updates)
		})
		if err != nil {
			app.locked = true
			app.lockErr = "account registry initialization failed"
		}
	}
	var activityLog *slog.Logger
	if !app.locked {
		app.activity, err = gwlog.OpenActivity(cfg.ActivityLogPath)
		if err != nil {
			app.store.Close()
			return nil, errors.New("startup: local activity log unavailable")
		}
		activityLog = gwlog.New(app.activity, redactor)
	}

	oauthCreds, oauthErr := oauth.CredentialsFromEnv()
	if oauthErr != nil {
		app.log.Warn("oauth credentials not configured; OAuth account onboarding disabled")
	}
	oauthClient := &oauth.Client{
		HTTP:        &http.Client{Timeout: 30 * time.Second},
		Credentials: oauthCreds,
		TokenURL:    opts.oauthTokenURL,
	}
	upClient := upstream.New(cfg, nil)
	if opts.upstreamBaseURL != "" {
		_ = upClient.SetBaseForTest(opts.upstreamBaseURL)
	}
	val := &validate.Validator{Call: upClient.Validate}
	userInfoURL := opts.userInfoURL
	if userInfoURL == "" {
		userInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"
	}
	userInfoEmail := newUserInfoEmailFunc(oauthClient.HTTP, userInfoURL, func() bool {
		return app.stops != nil && app.stops.Snapshot().KillSwitch
	})

	metaStore := newCatalogMetadataStore()
	var modelLocks *pipeline.ModelLockRegistry
	var hiddenModels *pipeline.HiddenModelsRegistry
	var quotaPool *accountQuotaPool
	var refreshAccountFn func(context.Context, string) error
	var probeAccountFn func(context.Context, string) (stops.UnparkResult, error)
	var reprovisionAccountFn func(context.Context, string) (stops.UnparkResult, error)
	if !app.locked {
		app.stops, err = stops.New(stops.Options{
			Registry: app.registry,
			Persist:  pipeline.StopsStore(doc),
			Logger:   app.log,
			Activity: activityLog,
			Clock:    opts.clock,
			ServerJitter: func() time.Duration {
				span := config.ServerErrorCooldownMax - config.ServerErrorCooldownMin
				if span <= 0 {
					return 0
				}
				n, rerr := rand.Int(rand.Reader, big.NewInt(int64(span)+1))
				if rerr != nil {
					return 0
				}
				return time.Duration(n.Int64())
			},
		})
		if err != nil {
			app.locked = true
			app.lockErr = "stops initialization failed: " + err.Error()
			app.log.Error("stops initialization failed", "error", err)
		}
	}
	if !app.locked {
		app.breaker, err = breaker.New(breaker.Options{
			Persist: pipeline.BreakerStore(doc),
		})
		if err != nil {
			app.locked = true
			app.lockErr = "breaker initialization failed: " + err.Error()
			app.log.Error("breaker initialization failed", "error", err)
		}
	}
	if !app.locked {
		modelLocks, err = pipeline.NewModelLockRegistry(pipeline.ModelLockStore(doc))
		if err != nil {
			app.locked = true
			app.lockErr = "model locks initialization failed: " + err.Error()
			app.log.Error("model locks initialization failed", "error", err)
		}
	}
	if !app.locked {
		hiddenModels, err = pipeline.NewHiddenModelsRegistry(pipeline.HiddenModelsStore(doc))
		if err != nil {
			app.locked = true
			app.lockErr = "hidden models initialization failed: " + err.Error()
			app.log.Error("hidden models initialization failed", "error", err)
		}
	}
	if !app.locked {
		app.pacing = pacing.NewGate(pacing.Options{})
		app.dedup = pacing.NewDedupGuard(nil)
		ref := refresher.New(app.registry, *oauthClient)
		if opts.clock != nil {
			ref.SetClock(opts.clock)
		}
		app.catalog, err = catalog.Open(
			newCatalogFetchFunc(app.registry, app.stops, ref, upClient, metaStore, modelLocks, redactor),
			pipeline.CatalogStore(doc),
			catalog.WithHealth(app.breaker),
			catalog.WithMetadata(metaStore),
			catalog.WithClock(opts.clock),
		)
		if err != nil {
			app.locked = true
			app.lockErr = "catalog initialization failed: " + err.Error()
			app.log.Error("catalog initialization failed", "error", err)
		} else {
			quotaPool = newAccountQuotaPool(app.registry, app.stops, app.pacing, ref, upClient, metaStore, modelLocks, redactor, activityLog, opts.clock)
			refreshAccountFn = newAdminRefreshFunc(app.stops, app.pacing, ref)
			probeAccountFn = newAdminProbeFunc(app.registry, app.stops, app.pacing, ref, val, redactor)
			reprovisionAccountFn = newAdminReprovisionFunc(app.registry, app.stops, app.pacing, ref, val, redactor)
			app.orch = &pipeline.Orchestrator{
				Registry:       app.registry,
				Stops:          app.stops,
				Breaker:        app.breaker,
				Quotas:         quotaPool.snapshotMap(),
				QuotaFor:       quotaPool.get,
				Pacing:         app.pacing,
				Dedup:          app.dedup,
				Refresher:      ref,
				Upstream:       upClient,
				Resolver:       variants.Resolver{Lookup: metaStore.variantsLookup(&app.catalog, func() bool { return app.locked }), Log: activityLog},
				Sessions:       pipeline.NewSessionTracker(opts.clock, config.ConversationIdleMin),
				Clock:          opts.clock,
				RegisterSecret: redactor.Register,
				SeamlessSwitch: cfg.SeamlessSwitch,
				SwitchStore:    pipeline.SwitchStore(doc),
				ModelLocks:     modelLocks,
				Activity:       activityLog,
			}
		}
	}
	if app.locked && app.activity != nil {
		_ = app.activity.Close()
		app.activity = nil
		activityLog = nil
	}

	app.health = health.NewHandler(health.Dependencies{
		Version:      buildVersion,
		Clock:        opts.clock,
		Locked:       app.locked,
		LockError:    app.lockErr,
		Registry:     app.registry,
		Catalog:      app.catalog,
		Stops:        app.stops,
		Breaker:      app.breaker,
		HiddenModels: func(id string) bool { return hiddenModels.IsHidden(id) },
		QuotaFamilies: func(accountID string) map[string]quota.FamilyView {
			if quotaPool == nil {
				return nil
			}
			if ctl := quotaPool.get(accountID); ctl != nil {
				return ctl.Families()
			}
			return nil
		},
	})

	listenAddr := cfg.ListenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	_, port, _ := net.SplitHostPort(listenAddr)
	hashPath := cfg.AdminHashPath
	if hashPath == "" {
		hashPath = filepath.Join(cfg.StateDir, "admin.hash")
	}
	app.admin, err = admin.NewHandler(admin.Dependencies{
		Version:            buildVersion,
		Locked:             app.locked,
		LockError:          app.lockErr,
		AdminHashPath:      hashPath,
		ActivityLogPath:    cfg.ActivityLogPath,
		ListenPort:         port,
		Clock:              opts.clock,
		Logger:             app.log,
		Activity:           activityLog,
		Registry:           app.registry,
		Validator:          val,
		OAuthClient:        oauthClient,
		OAuthCreds:         oauthCreds,
		UserInfoEmail:      userInfoEmail,
		Stops:              app.stops,
		Breaker:            app.breaker,
		Catalog:            app.catalog,
		Health:             app.health,
		RefreshAccount:     refreshAccountFn,
		ProbeAccount:       probeAccountFn,
		ReprovisionAccount: reprovisionAccountFn,
		RefreshCatalog: func(ctx context.Context) error {
			if app.locked || app.catalog == nil {
				return store.ErrLocked
			}
			accID := activeCatalogAccountID(app.registry)
			if app.stops != nil {
				if err := app.stops.CheckControl(accID); err != nil {
					return err
				}
			}
			if app.pacing != nil && accID != "" {
				rel, err := app.pacing.AcquireControl(ctx, accID)
				if err != nil {
					return err
				}
				defer rel()
			}
			_, err := app.catalog.List(true)
			return err
		},
		LockedModels: func(accountID string) []string {
			return modelLocks.LockedModels(accountID)
		},
		HiddenModels:   hiddenModels,
		SeamlessSwitch: cfg.SeamlessSwitch,
	})
	if err != nil {
		if app.activity != nil {
			_ = app.activity.Close()
		}
		app.store.Close()
		return nil, err
	}

	mux := http.NewServeMux()
	routes.Register(mux, routes.Dependencies{
		Locked:       app.locked,
		Health:       app.health,
		Catalog:      app.catalog,
		Orchestrator: app.orch,
		Stops:        app.stops,
		Pacing:       app.pacing,
		ActiveID:     func() string { return activeCatalogAccountID(app.registry) },
		HiddenModels: func(id string) bool { return hiddenModels.IsHidden(id) },
	})
	app.admin.Register(mux)

	app.server, err = server.New(server.Options{
		Addr:       listenAddr,
		APIKeyHash: cfg.APIKeyHash,
		HasAPIKey:  cfg.HasAPIKey,
		Logger:     app.log,
		Handler:    mux,
	})
	if err != nil {
		if app.activity != nil {
			_ = app.activity.Close()
		}
		app.store.Close()
		return nil, err
	}

	return app, nil
}

func registerAccountSecrets(raw []byte, redactor *gwlog.Redactor) {
	var snapshot struct {
		Accounts []struct {
			AccessToken   string `json:"access_token"`
			RefreshToken  string `json:"refresh_token"`
			ValidationURL string `json:"validation_url"`
			StateMsg      string `json:"state_msg"`
		} `json:"accounts"`
	}
	if json.Unmarshal(raw, &snapshot) != nil {
		return
	}
	for _, account := range snapshot.Accounts {
		redactor.Register(account.AccessToken, account.RefreshToken, account.ValidationURL, account.StateMsg)
	}
}

func run(ctx context.Context, cfg config.Config, output io.Writer) (result error) {
	app, err := assemble(cfg, output)
	if err != nil {
		return err
	}
	defer app.store.Close()
	defer func() {
		if app.activity != nil {
			if err := app.activity.Close(); err != nil {
				app.log.Error("activity log closed with a persistence failure")
				result = errors.New("lifecycle: activity persistence failed")
			}
		}
	}()
	addr, err := app.server.Start()
	if err != nil {
		return err
	}
	state := "ready"
	if app.locked {
		state = "locked"
	}
	app.log.Info("gateway started", "state", state, "addr", addr)
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.ShutdownDrain)
	defer cancel()
	_ = shutdownServer(app.server, shutdownCtx)
	app.log.Info("gateway stopped")
	return nil
}

var shutdownServer = func(s *server.Server, ctx context.Context) error {
	return s.Shutdown(ctx)
}
