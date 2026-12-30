package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	v1 "github.com/lens077/control-tower/api/config/v1"
	"github.com/lens077/control-tower/api/config/v1/configv1connect"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/data"
	"github.com/lens077/control-tower/services/config/internal/iam"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// Test-only localhost harness: actual production web bundle, Connect service and PostgreSQL,
// but explicitly synthetic OIDC identity. Nothing is enabled in the product server.
func TestRecycleBrowserIsolated(t *testing.T) {
	dsn := os.Getenv("CONFIG_RECYCLE_BROWSER_DSN")
	if dsn == "" {
		t.Skip("requires dedicated temporary PostgreSQL database and built web distribution")
	}
	t.Setenv("CONFIG_RECYCLE_PURGE_ENABLED", "false")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Equal(t, "recycle_test", cfg.ConnConfig.User)
	require.Equal(t, "postgres", cfg.ConnConfig.Database)
	require.Nil(t, cfg.ConnConfig.TLSConfig)
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer admin.Close()
	// New unique DB on the explicitly disposable cluster; no DROP or existing schema resets.
	dbName := fmt.Sprintf("recycle_browser_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, "CREATE DATABASE "+dbName)
	require.NoError(t, err)
	cfg.ConnConfig.Database = dbName
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	sqlDB := stdlib.OpenDB(*cfg.ConnConfig)
	defer sqlDB.Close()
	require.NoError(t, goose.SetDialect("postgres"))
	require.NoError(t, goose.UpContext(ctx, sqlDB, "../data/migrations"))
	repo := data.NewConfigRepo(nil, data.NewData(pool, nil, zap.NewNop()), zap.NewNop())
	uc := biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())
	put := func(ns, env, key, val string, secret bool) *biz.ConfigEntry {
		e, _, err := uc.PutKey(ctx, biz.PutParams{Namespace: ns, Environment: env, Key: key, Format: biz.FormatYAML, Value: val, IsSecret: secret, Description: "synthetic", Author: "test"})
		require.NoError(t, err)
		return e
	}
	del := func(e *biz.ConfigEntry) {
		result, err := uc.DeleteKey(ctx, biz.DeleteParams{Namespace: e.Namespace, Environment: e.Environment, Key: e.Key, Actor: "synthetic-admin", ExpectedEntryID: e.ID, ExpectedVersion: e.Version})
		require.NoError(t, err)
		require.NotNil(t, result)
	}
	put("product", "prod", "bootstrap.yaml", "port: 8080", false)
	put("product", "prod", "bootstrap.yaml", "port: 8081", false)
	put("product", "prod", "search/index.yaml", "enabled: true", false)
	del(put("gateway", "pre", "routes.yaml", "route: old", false))
	put("gateway", "pre", "routes.yaml", "route: new", false)
	near := put("cart", "dev", "secrets/old.yaml", "placeholder: synthetic", true)
	del(near)
	_, err = pool.Exec(ctx, "UPDATE config.entry SET deleted_at=clock_timestamp()-interval '166 hours',expires_at=clock_timestamp()+interval '2 hours' WHERE id=$1", near.ID)
	require.NoError(t, err)
	expired := put("cart", "dev", "expired.yaml", "expired: true", false)
	del(expired)
	_, err = pool.Exec(ctx, "UPDATE config.entry SET deleted_at=clock_timestamp()-interval '170 hours',expires_at=clock_timestamp()-interval '2 hours' WHERE id=$1", expired.ID)
	require.NoError(t, err)
	del(put("product", "prod", "legacy/cache.yaml", "cache: old", false))
	mux := http.NewServeMux()
	srv := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(srv, &ConfigService{uc: uc, log: zap.NewNop()})
	connecthttp.Mount(mux, srv)

	// Model the pre-recycle route table on a separate mux. Only legacy DeleteKey
	// is recognized; its destructive behavior is deliberately confined to the
	// exact synthetic browser fixture. RecycleKey does not exist on this server.
	original, err := uc.GetKey(ctx, "product", "prod", "bootstrap.yaml")
	require.NoError(t, err)
	originalRevs, err := uc.ListRevisions(ctx, "product", "prod", "bootstrap.yaml")
	require.NoError(t, err)
	var oldDeleteCalls, oldRecycleMisses, newListCalls atomic.Int32
	legacyMux := http.NewServeMux()
	legacyMux.HandleFunc("/config.v1.ConfigService/DeleteKey", func(w http.ResponseWriter, r *http.Request) {
		oldDeleteCalls.Add(1)
		var request v1.DeleteKeyRequest
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err == nil {
			if strings.Contains(r.Header.Get("Content-Type"), "json") {
				err = json.Unmarshal(raw, &request)
			} else {
				err = proto.Unmarshal(raw, &request)
			}
		}
		if err != nil || request.Namespace != "product" || request.Environment != "prod" || request.Key != "bootstrap.yaml" {
			http.Error(w, "test fixture scope mismatch", http.StatusBadRequest)
			return
		}
		// Legacy server ignores newly added expected ID/version fields and cascades.
		_, err = pool.Exec(r.Context(), "DELETE FROM config.entry WHERE namespace='product' AND environment='prod' AND key='bootstrap.yaml'")
		if err != nil {
			http.Error(w, "test legacy delete failed", 500)
			return
		}
		if strings.Contains(r.Header.Get("Content-Type"), "json") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
		} else {
			w.Header().Set("Content-Type", "application/proto")
			payload, _ := proto.Marshal(&v1.DeleteKeyResponse{Deleted: true})
			_, _ = w.Write(payload)
		}
	})
	dist, err := filepath.Abs("../../../../web/dist")
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dist, "index.html"))
	claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "name": "synthetic-admin", "isAdmin": true})
	token := "test." + base64.RawURLEncoding.EncodeToString(claims) + ".synthetic"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/config.json":
			origin := "http://" + r.Host
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": origin, "casdoor": map[string]string{"serverUrl": origin, "clientId": "synthetic", "organizationName": "test", "appName": "test", "redirectPath": "/callback"}})
		case r.URL.Path == "/login/oauth/authorize":
			q := url.Values{"code": {"synthetic"}, "state": {r.URL.Query().Get("state")}}
			http.Redirect(w, r, "/callback?"+q.Encode(), http.StatusFound)
		case r.URL.Path == "/api/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "expires_in": 3600})
		case r.URL.Path == "/__test/recycle-rollback-proof":
			current, e := uc.GetKey(r.Context(), "product", "prod", "bootstrap.yaml")
			revisions, re := uc.ListRevisions(r.Context(), "product", "prod", "bootstrap.yaml")
			unchanged := e == nil && re == nil && current.ID == original.ID && current.Version == original.Version && current.Value == original.Value && current.Format == original.Format && current.IsSecret == original.IsSecret && current.Description == original.Description && current.UpdatedBy == original.UpdatedBy && current.CreatedAt.Equal(original.CreatedAt) && current.UpdatedAt.Equal(original.UpdatedAt) && len(revisions) == len(originalRevs)
			if unchanged {
				for i, rev := range revisions {
					old := originalRevs[i]
					if rev.ID != old.ID || rev.Value != old.Value || rev.Version != old.Version || rev.Author != old.Author || rev.Comment != old.Comment || !rev.CreatedAt.Equal(old.CreatedAt) {
						unchanged = false
						break
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"unchanged": unchanged, "oldDeleteCalls": oldDeleteCalls.Load(), "oldRecycleMisses": oldRecycleMisses.Load(), "newListCalls": newListCalls.Load()})
		case strings.HasPrefix(r.URL.Path, "/config.v1.ConfigService/"):
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "synthetic test auth required", http.StatusUnauthorized)
				return
			}
			if r.Header.Get("X-Test-Backend") == "legacy" {
				if r.URL.Path == "/config.v1.ConfigService/RecycleKey" {
					oldRecycleMisses.Add(1)
				}
				legacyMux.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == "/config.v1.ConfigService/ListDeletedKeys" {
				newListCalls.Add(1)
			}
			mux.ServeHTTP(w, r.WithContext(iam.ContextWithPrincipal(r.Context(), iam.Principal{Name: "synthetic-admin"})))
		default:
			file := filepath.Join(dist, filepath.Clean("/"+r.URL.Path))
			if info, e := os.Stat(file); e == nil && !info.IsDir() {
				http.ServeFile(w, r, file)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/assets/") || strings.HasPrefix(r.URL.Path, "/vs/") {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, filepath.Join(dist, "index.html"))
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	script, err := filepath.Abs("../../../../e2e/recycle-bin-isolated.mjs")
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, "node", script, server.URL)
	cmd.Env = append(os.Environ(), "CONFIG_RECYCLE_BROWSER_EVIDENCE="+os.Getenv("CONFIG_RECYCLE_BROWSER_EVIDENCE"))
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	require.NoError(t, err)
	require.Zero(t, oldDeleteCalls.Load(), "legacy hard-delete endpoint must never be called")
	require.Positive(t, oldRecycleMisses.Load(), "browser must actually make an unsupported RecycleKey request")
	require.Positive(t, newListCalls.Load(), "browser must probe the newer service first")
	// Final proof: browser actually restored original current active key, and purged its selected fake retired key.
	e, err := uc.GetKey(ctx, "product", "prod", "bootstrap.yaml")
	require.NoError(t, err)
	require.Equal(t, int32(2), e.Version)
	require.Equal(t, "port: 8081", e.Value)
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM config.entry WHERE namespace='product' AND environment='prod' AND key='legacy/cache.yaml'").Scan(&count))
	require.Zero(t, count)
}
