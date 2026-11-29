// Package clienttest provides an integration test harness that launches a real
// LyraGate HTTP gateway against a local scripted mockupstream for testing and
// development only.
package clienttest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/breaker"
	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/health"
	"lyragate/internal/mockupstream"
	"lyragate/internal/pacing"
	"lyragate/internal/pipeline"
	"lyragate/internal/quota"
	"lyragate/internal/routes"
	"lyragate/internal/server"
	"lyragate/internal/stops"
	"lyragate/internal/store"
	"lyragate/internal/upstream"
	"lyragate/internal/variants"
)

// Gateway wraps a running LyraGate HTTP server and local mockupstream.
type Gateway struct {
	BaseURL  string
	APIKey   string
	Mock     *mockupstream.Server
	MockHTTP *httptest.Server
	Store    *store.Store
	Registry *accounts.Registry
	Stops    *stops.Controller
	Breaker  *breaker.Controller
	Quotas   map[string]*quota.Controller
	Server   *server.Server
	Upstream *upstream.Client
}

// Start launches an in-process gateway backed by a real encrypted store and
// real HTTP server on 127.0.0.1:0, talking to a local mockupstream.
func Start(t *testing.T, stateDir string, key []byte, now time.Time) *Gateway {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(stateDir, "accounts.store")
	st, err := store.Open(storePath, key, store.WithMigration(1, accounts.MigrateV1ToV2))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	var snap accounts.Snapshot
	var docMap map[string]json.RawMessage
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &docMap)
		_ = json.Unmarshal(raw, &snap)
	}
	reg, err := accounts.NewRegistry(snap, func(next accounts.Snapshot) error {
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		var merged map[string]json.RawMessage
		if json.Unmarshal(b, &merged) != nil {
			return err
		}
		curRaw, _ := st.Load()
		var curMap map[string]json.RawMessage
		if len(curRaw) > 0 {
			_ = json.Unmarshal(curRaw, &curMap)
		}
		for k, v := range curMap {
			if _, ok := merged[k]; !ok {
				merged[k] = v
			}
		}
		out, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		return st.Save(json.RawMessage(out))
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(reg.Snapshot().Accounts) == 0 {
		acc, err := accounts.NewAccount(accounts.Input{
			ID:        "acc-1",
			Label:     "canary@example.com",
			ProjectID: "proj-1",
			Tokens: accounts.Tokens{
				AccessToken:  "SYNTHETIC_TEST_ACCESS",
				RefreshToken: "SYNTHETIC_TEST_REFRESH",
				ExpiresAt:    now.Add(24 * time.Hour),
			},
			StoredAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := acc.Transition(accounts.ProbeSucceeded, accounts.Evidence{
			ProbeSucceeded: true,
			ProjectID:      "proj-1",
			At:             now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := reg.AddValidated(acc); err != nil {
			t.Fatal(err)
		}
		if err := reg.AssignRole("acc-1", "gemini", accounts.Active); err != nil {
			t.Fatal(err)
		}
	}

	mock := mockupstream.New()
	mockHTTP := httptest.NewServer(mock)

	up := upstream.NewForTest(config.Config{UpstreamUserAgent: config.DefaultUpstreamUserAgent}, nil)
	if err := up.SetBaseForTest(mockHTTP.URL); err != nil {
		t.Fatal(err)
	}

	doc := pipeline.Document{
		Load: func() (json.RawMessage, error) { return st.Load() },
		Save: func(raw json.RawMessage) error { return st.Save(raw) },
	}
	stCtl, err := stops.New(stops.Options{Registry: reg, Persist: pipeline.StopsStore(doc)})
	if err != nil {
		t.Fatal(err)
	}
	brCtl, err := breaker.New(breaker.Options{Persist: pipeline.BreakerStore(doc)})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(
		func(time.Time) ([]string, error) { return []string{"gemini-3"}, nil },
		pipeline.CatalogStore(doc),
		catalog.WithHealth(brCtl),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cat.List(false)

	gate := pacing.NewGate(pacing.Options{Jitter: func() time.Duration { return 0 }})
	dedup := pacing.NewDedupGuard(nil)
	qctl, err := quota.New("acc-1", quota.Snapshot{}, func() time.Time { return time.Now().UTC() }, gate,
		func(string, string) (quota.Observation, error) {
			cur := time.Now().UTC()
			return quota.Observation{
				FiveHour: quota.Bucket{Fraction: 0.9, ResetAt: cur.Add(5 * time.Hour)},
				Weekly:   quota.Bucket{Fraction: 0.9, ResetAt: cur.Add(7 * 24 * time.Hour)},
				At:       cur,
			}, nil
		},
		quota.PersistFunc(func(account, family string, o accounts.QuotaObservation) error {
			return reg.UpdateQuota(account, family, o)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	cur := time.Now().UTC()
	_ = qctl.Observe("gemini", quota.Observation{
		FiveHour: quota.Bucket{Fraction: 0.9, ResetAt: cur.Add(5 * time.Hour)},
		Weekly:   quota.Bucket{Fraction: 0.9, ResetAt: cur.Add(7 * 24 * time.Hour)},
		At:       cur,
	})

	orch := &pipeline.Orchestrator{
		Registry: reg,
		Stops:    stCtl,
		Breaker:  brCtl,
		Quotas:   map[string]*quota.Controller{"acc-1": qctl},
		Pacing:   gate,
		Dedup:    dedup,
		Upstream: up,
		Resolver: variants.Resolver{
			Metadata: variants.Metadata{
				"gemini-3": {{ID: "gemini-3", Level: "medium", Budget: 1024}},
			},
		},
		Sessions: pipeline.NewSessionTracker(nil, config.ConversationIdleMin),
	}

	hHandler := health.NewHandler(health.Dependencies{
		Version:  "clienttest",
		Registry: reg,
		Catalog:  cat,
		Stops:    stCtl,
		Breaker:  brCtl,
	})
	mux := http.NewServeMux()
	routes.Register(mux, routes.Dependencies{
		Health:       hHandler,
		Catalog:      cat,
		Orchestrator: orch,
		Stops:        stCtl,
		Pacing:       gate,
	})

	apiKey := "synthetic-clienttest-api-key"
	srv, err := server.New(server.Options{
		Addr:       "127.0.0.1:0",
		APIKeyHash: sha256.Sum256([]byte(apiKey)),
		HasAPIKey:  true,
		Handler:    mux,
	})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}

	gw := &Gateway{
		BaseURL:  "http://" + addr,
		APIKey:   apiKey,
		Mock:     mock,
		MockHTTP: mockHTTP,
		Store:    st,
		Registry: reg,
		Stops:    stCtl,
		Breaker:  brCtl,
		Quotas:   map[string]*quota.Controller{"acc-1": qctl},
		Server:   srv,
		Upstream: up,
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		mockHTTP.Close()
		_ = st.Close()
	})
	return gw
}
