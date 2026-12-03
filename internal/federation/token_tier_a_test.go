package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/ruler"
	doctorstore "github.com/radryc/doctor/internal/store"
)

type tierAStaticResolver struct {
	token   string
	err     error
	resolve int
	invalid int
	size    int
}

func (r *tierAStaticResolver) Resolve(context.Context, Target) (string, error) {
	r.resolve++
	return r.token, r.err
}

func (r *tierAStaticResolver) Invalidate(Target) { r.invalid++ }
func (r *tierAStaticResolver) CacheSize() int    { return r.size }

func TestTierAEnvTokenResolver(t *testing.T) {
	ctx := context.Background()
	resolver := EnvTokenResolver{}
	if token, err := resolver.Resolve(ctx, Target{Token: "direct", TokenEnv: "IGNORED"}); err != nil || token != "direct" {
		t.Fatalf("direct = %q %v", token, err)
	}
	if _, err := resolver.Resolve(ctx, Target{}); !errors.Is(err, ErrTokenRefUnsupported) {
		t.Fatalf("missing env err = %v", err)
	}
	if _, err := resolver.Resolve(ctx, Target{TokenEnv: "TIER_A_MISSING_TOKEN"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("empty env err = %v", err)
	}
	t.Setenv("TIER_A_TOKEN", "env-token")
	if token, err := resolver.Resolve(ctx, Target{TokenEnv: "TIER_A_TOKEN"}); err != nil || token != "env-token" {
		t.Fatalf("env token = %q %v", token, err)
	}
	resolver.Invalidate(Target{})
}

func TestChainTokenResolver(t *testing.T) {
	ctx := context.Background()
	unsupported := &tierAStaticResolver{err: ErrTokenRefUnsupported}
	notFound := &tierAStaticResolver{err: ErrTokenNotFound}
	success := &tierAStaticResolver{token: "token", size: 2}
	hard := &tierAStaticResolver{err: errors.New("boom"), size: 3}

	chain := ChainTokenResolver{nil, unsupported, notFound, success}
	if token, err := chain.Resolve(ctx, Target{}); err != nil || token != "token" {
		t.Fatalf("chain = %q %v", token, err)
	}
	if chain.CacheSize() != 2 {
		t.Fatalf("cache size = %d", chain.CacheSize())
	}
	chain.Invalidate(Target{})
	if success.invalid != 1 {
		t.Fatal("invalidate not propagated")
	}

	if _, err := (ChainTokenResolver{nil, hard, unsupported}).Resolve(ctx, Target{}); err == nil || err.Error() != "boom" {
		t.Fatalf("hard err = %v", err)
	}
	if _, err := (ChainTokenResolver{unsupported}).Resolve(ctx, Target{}); !errors.Is(err, ErrTokenRefUnsupported) {
		t.Fatalf("unsupported err = %v", err)
	}
	if _, err := (ChainTokenResolver{notFound}).Resolve(ctx, Target{}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("notfound err = %v", err)
	}
	if (ChainTokenResolver{nil}).CacheSize() != 0 {
		t.Fatal("nil chain cache size")
	}
}

func tierAGuardianServer(t *testing.T, status int, payload any) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-Guardian-Internal-Token") != "internal" {
			t.Errorf("missing internal token")
		}
		w.WriteHeader(status)
		if payload != nil {
			_ = json.NewEncoder(w).Encode(payload)
		}
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func TestGuardianTokenResolver(t *testing.T) {
	ctx := context.Background()

	if token, err := (&GuardianTokenResolver{}).Resolve(ctx, Target{Token: "direct"}); err != nil || token != "direct" {
		t.Fatalf("direct = %q %v", token, err)
	}
	if _, err := (&GuardianTokenResolver{}).Resolve(ctx, Target{TokenEnv: "X"}); !errors.Is(err, ErrTokenRefUnsupported) {
		t.Fatalf("token env err = %v", err)
	}
	if _, err := (&GuardianTokenResolver{}).Resolve(ctx, Target{TokenRef: "://bad"}); err == nil {
		t.Fatal("expected ref parse error")
	}

	server, calls := tierAGuardianServer(t, http.StatusOK, map[string]any{"token": "abc"})
	resolver := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: server.URL, Token: "internal", CacheTTL: time.Minute})
	target := Target{ID: "pusher", TokenRef: "guardian-pusher://pusher"}
	if token, err := resolver.Resolve(ctx, target); err != nil || token != "abc" {
		t.Fatalf("token = %q %v", token, err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d", *calls)
	}
	if token, err := resolver.Resolve(ctx, target); err != nil || token != "abc" {
		t.Fatalf("cached = %q %v", token, err)
	}
	if *calls != 1 {
		t.Fatalf("cache miss, calls = %d", *calls)
	}
	if resolver.CacheSize() != 1 {
		t.Fatalf("cache size = %d", resolver.CacheSize())
	}
	resolver.Invalidate(target)
	if resolver.CacheSize() != 0 {
		t.Fatal("invalidate did not clear cache")
	}
	if _, err := resolver.Resolve(ctx, target); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("calls after invalidate = %d", *calls)
	}

	t.Setenv("TIER_A_GUARDIAN_ENV", "env-token")
	envServer, _ := tierAGuardianServer(t, http.StatusOK, map[string]any{"tokenEnv": "TIER_A_GUARDIAN_ENV"})
	envResolver := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: envServer.URL, Token: "internal"})
	if token, err := envResolver.Resolve(ctx, Target{ID: "pusher"}); err != nil || token != "env-token" {
		t.Fatalf("env token = %q %v", token, err)
	}

	emptyServer, _ := tierAGuardianServer(t, http.StatusOK, map[string]any{})
	if _, err := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: emptyServer.URL, Token: "internal"}).Resolve(ctx, Target{ID: "pusher"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("empty payload err = %v", err)
	}

	missingServer, _ := tierAGuardianServer(t, http.StatusNotFound, nil)
	if _, err := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: missingServer.URL, Token: "internal"}).Resolve(ctx, Target{ID: "pusher"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("404 err = %v", err)
	}

	failServer, _ := tierAGuardianServer(t, http.StatusInternalServerError, nil)
	if _, err := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: failServer.URL, Token: "internal"}).Resolve(ctx, Target{ID: "pusher"}); err == nil {
		t.Fatal("expected HTTP error")
	}

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer badJSON.Close()
	if _, err := NewGuardianTokenResolver(GuardianTokenResolverOptions{BaseURL: badJSON.URL}).Resolve(ctx, Target{ID: "pusher"}); err == nil {
		t.Fatal("expected decode error")
	}

	if _, err := NewGuardianTokenResolver(GuardianTokenResolverOptions{}).Resolve(ctx, Target{ID: "pusher"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("missing base URL err = %v", err)
	}

	var nilResolver *GuardianTokenResolver
	if nilResolver.CacheSize() != 0 {
		t.Fatal("nil cache size")
	}
	if defaults := NewGuardianTokenResolver(GuardianTokenResolverOptions{}); defaults.cacheTTL != 5*time.Minute || defaults.negativeTTL != 30*time.Second {
		t.Fatalf("defaults = %#v", defaults)
	}
}

func TestGuardianPusherName(t *testing.T) {
	cases := []struct {
		name    string
		target  Target
		want    string
		wantErr error
	}{
		{"id fallback", Target{ID: "pusher"}, "pusher", nil},
		{"env unsupported", Target{TokenEnv: "X"}, "", ErrTokenRefUnsupported},
		{"guardian ref", Target{TokenRef: "guardian-pusher://pusher"}, "pusher", nil},
		{"guardian path", Target{TokenRef: "guardian-pusher:///team/pusher"}, "team/pusher", nil},
		{"other scheme", Target{TokenRef: "vault://secret"}, "", ErrTokenRefUnsupported},
		{"empty ref", Target{TokenRef: "guardian-pusher:///"}, "", ErrTokenRefUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := guardianPusherName(tc.target)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got = %q err=%v", got, err)
			}
		})
	}
	if _, err := guardianPusherName(Target{TokenRef: "://bad"}); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestBundleTokenResolverAndWriter(t *testing.T) {
	ctx := context.Background()
	files := ruler.NewMemoryStore()

	if token, err := (&BundleTokenResolver{}).Resolve(ctx, Target{Token: "direct"}); err != nil || token != "direct" {
		t.Fatalf("direct = %q %v", token, err)
	}
	if _, err := (&BundleTokenResolver{}).Resolve(ctx, Target{TokenEnv: "X"}); !errors.Is(err, ErrTokenRefUnsupported) {
		t.Fatalf("env err = %v", err)
	}
	if _, err := (&BundleTokenResolver{}).Resolve(ctx, Target{TokenRef: "vault://x"}); !errors.Is(err, ErrTokenRefUnsupported) {
		t.Fatalf("scheme err = %v", err)
	}
	if _, err := (&BundleTokenResolver{}).Resolve(ctx, Target{ID: "x"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("nil files err = %v", err)
	}

	writer := NewTokenBundleWriter(files, "token", "//tokens//", "", 1)
	if writer.Root != "/tokens" || writer.Tenant != "default" || writer.ShardCount != 1 {
		t.Fatalf("writer defaults = %#v", writer)
	}
	if changed, err := writer.Write(ctx, map[string]string{}); err != nil || changed != 0 {
		t.Fatalf("empty write = %d %v", changed, err)
	}
	if changed, err := writer.Write(ctx, map[string]string{"": "x", "target": ""}); err != nil || changed != 0 {
		t.Fatalf("filtered write = %d %v", changed, err)
	}
	if changed, err := writer.Write(ctx, map[string]string{"target": "secret"}); err != nil || changed != 1 {
		t.Fatalf("write = %d %v", changed, err)
	}
	if changed, err := writer.Write(ctx, map[string]string{"target": "secret"}); err != nil || changed != 0 {
		t.Fatalf("idempotent write = %d %v", changed, err)
	}

	resolver := NewBundleTokenResolver(BundleTokenResolverOptions{Files: files, Root: "tokens", ShardCount: 1})
	if token, err := resolver.Resolve(ctx, Target{ID: "target", TokenRef: "monofs-token://target"}); err != nil || token != "secret" {
		t.Fatalf("resolve = %q %v", token, err)
	}
	if resolver.CacheSize() != 1 {
		t.Fatalf("cache size = %d", resolver.CacheSize())
	}
	if _, err := resolver.Resolve(ctx, Target{ID: "missing"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("missing token err = %v", err)
	}
	resolver.Invalidate(Target{ID: "target"})
	if resolver.CacheSize() != 0 {
		t.Fatal("invalidate did not clear shard")
	}

	// Removing all tokens rewrites the shard.
	if changed, err := writer.Write(ctx, map[string]string{}); err != nil || changed != 1 {
		t.Fatalf("clear write = %d %v", changed, err)
	}
	resolver.Invalidate(Target{ID: "target"})
	if _, err := resolver.Resolve(ctx, Target{ID: "target"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("cleared token err = %v", err)
	}

	// Missing shard surfaces not-found.
	empty := NewBundleTokenResolver(BundleTokenResolverOptions{Files: ruler.NewMemoryStore(), ShardCount: 1})
	if _, err := empty.Resolve(ctx, Target{ID: "target"}); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("missing shard err = %v", err)
	}

	// Corrupt shard JSON surfaces a parse error.
	corruptFiles := ruler.NewMemoryStore()
	target := Target{ID: "corrupt"}
	corruptResolver := NewBundleTokenResolver(BundleTokenResolverOptions{Files: corruptFiles, ShardCount: 1})
	shardPath := fmt.Sprintf("%s/%s/%04d.json", corruptResolver.root, corruptResolver.tenant, corruptResolver.shardFor(target.ID))
	_, err := corruptFiles.UpsertPaths(ctx, "", []doctorstore.PathWrite{{
		LogicalPath: shardPath, Content: []byte("{"), ExpectedVersionID: "",
	}}, doctorstore.MutationContext{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := corruptResolver.Resolve(ctx, target); err == nil {
		t.Fatal("expected corrupt shard error")
	}

	// Encrypted bundles require the matching key.
	encryptedFiles := ruler.NewMemoryStore()
	encryptedWriter := NewTokenBundleWriter(encryptedFiles, "", "", "", 1)
	encryptedWriter.Key = []byte("operator-key")
	if _, err := encryptedWriter.Write(ctx, map[string]string{"secure": "token"}); err != nil {
		t.Fatal(err)
	}
	withKey := NewBundleTokenResolver(BundleTokenResolverOptions{Files: encryptedFiles, ShardCount: 1})
	withKey.Key = []byte("operator-key")
	if token, err := withKey.Resolve(ctx, Target{ID: "secure"}); err != nil || token != "token" {
		t.Fatalf("encrypted resolve = %q %v", token, err)
	}
	withoutKey := NewBundleTokenResolver(BundleTokenResolverOptions{Files: encryptedFiles, ShardCount: 1})
	if _, err := withoutKey.Resolve(ctx, Target{ID: "secure"}); err == nil {
		t.Fatal("expected missing key error")
	}
	wrongKey := NewBundleTokenResolver(BundleTokenResolverOptions{Files: encryptedFiles, ShardCount: 1})
	wrongKey.Key = []byte("wrong")
	if _, err := wrongKey.Resolve(ctx, Target{ID: "secure"}); err == nil {
		t.Fatal("expected decrypt error")
	}
	if _, err := (&TokenBundleWriter{}).Write(ctx, nil); err == nil {
		t.Fatal("nil writer should fail")
	}
}

func TestTokenBundleHelpers(t *testing.T) {
	if !equalStringMaps(map[string]string{"a": "1"}, map[string]string{"a": "1"}) {
		t.Fatal("equal maps")
	}
	if equalStringMaps(map[string]string{"a": "1"}, map[string]string{"a": "2"}) {
		t.Fatal("unequal maps")
	}
	if equalStringMaps(map[string]string{"a": "1"}, map[string]string{}) {
		t.Fatal("length mismatch")
	}
	if trimSlashes("///a/b///") != "a/b" {
		t.Fatalf("trim = %q", trimSlashes("///a/b///"))
	}
	if _, err := decryptTokenMap("not-base64", []byte("key")); err == nil {
		t.Fatal("expected ciphertext decode error")
	}
	if _, err := decryptTokenMap("not-base64", nil); err == nil {
		t.Fatal("expected missing key error")
	}
	if tokens, err := decodeTokenShard(tokenShardDocument{}, nil); err != nil || len(tokens) != 0 {
		t.Fatalf("empty shard = %#v %v", tokens, err)
	}
}
