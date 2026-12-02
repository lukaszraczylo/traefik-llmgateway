package traefikllmgateway

import (
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func findUserSummary(users []userSummary, name string) (userSummary, bool) {
	for _, u := range users {
		if u.name == name {
			return u, true
		}
	}
	return userSummary{}, false
}

func TestSnapshot_IncludesOIDCUsers(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	if rec := fx.chat(t, fx.token(t, nil)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	users, groups := fx.gw.auth.snapshot()
	u, ok := findUserSummary(users, "oidc:alice@x.com")
	if !ok || u.source != "oidc" || u.groupName != "default" || u.limits.RequestsPerMinute != 50 {
		t.Fatalf("virtual user summary = %+v (found %v)", u, ok)
	}
	for _, g := range groups {
		if g.name == "default" && g.memberCount != 3 {
			t.Fatalf("default memberCount = %d, want 3 (admin1, dotted, oidc user)", g.memberCount)
		}
	}
}

func TestScopeExists_OIDCUser(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	if fx.gw.scopeExists("user", "oidc:alice@x.com") {
		t.Fatal("unseen virtual user must not exist yet")
	}
	if rec := fx.chat(t, fx.token(t, nil)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if !fx.gw.scopeExists("user", "oidc:alice@x.com") {
		t.Fatal("seen virtual user must be a known scope")
	}
}

func TestPruneRejections_KeepsOIDCUsers(t *testing.T) {
	fx := newOIDCGateway(t, func(cfg *Config) {
		cfg.Groups["default"].MemberLimits = &LimitsConfig{RequestsPerMinute: 1}
	})
	tok := fx.token(t, nil)
	fx.chat(t, tok)
	if rec := fx.chat(t, tok); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status %d, want 429", rec.Code)
	}
	has := func() bool {
		for _, r := range fx.gw.limiter.rejections.snapshot() {
			if r.kind == "user" && r.id == "oidc:alice@x.com" {
				return true
			}
		}
		return false
	}
	if !has() {
		t.Fatal("rejection not recorded for the virtual user")
	}
	fx.gw.pruneRejectionsAfterReload()
	if !has() {
		t.Fatal("a users-file reload must not prune a live virtual user's rejections")
	}
}

func newRegistryFixture(t *testing.T) (*oidcRegistry, *respClient, *fakeClock) {
	t.Helper()
	ln := newBehavioralRedisServer(t)
	client, err := buildRedisClient(&RedisConfig{Address: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	clock := newFakeClock()
	r := newOIDCRegistry(client, clock.Now, func(f func()) { f() }, func(string, ...any) {}, 4*oidcDefaultMaxUsers)
	return r, client, clock
}

func TestRegistry_PersistAndLoad(t *testing.T) {
	r, client, clock := newRegistryFixture(t)
	r.touch("oidc:a@x.com", "a@x.com", []string{"default"})
	recs, err := r.load()
	if err != nil {
		t.Fatal(err)
	}
	want := oidcRegistryRecord{Identity: "a@x.com", Groups: []string{"default"}, LastSeen: clock.Now().Unix()}
	if got := recs["oidc:a@x.com"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("record = %+v, want %+v", got, want)
	}

	marker := `{"identity":"a@x.com","groups":["marker"],"lastSeen":` + itoa(clock.Now().Unix()) + `}`
	if _, err = client.do("HSET", oidcRegistryKey, "oidc:a@x.com", marker); err != nil {
		t.Fatal(err)
	}
	clock.Advance(30 * time.Second)
	r.touch("oidc:a@x.com", "a@x.com", []string{"default"})
	recs, err = r.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := recs["oidc:a@x.com"]; !reflect.DeepEqual(got.Groups, []string{"marker"}) {
		t.Fatalf("a touch inside 60s must not write: %+v", got)
	}
	clock.Advance(31 * time.Second)
	r.touch("oidc:a@x.com", "a@x.com", []string{"default"})
	clock.Advance(3 * time.Second)
	recs, err = r.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := recs["oidc:a@x.com"]; !reflect.DeepEqual(got.Groups, []string{"default"}) {
		t.Fatalf("a touch after 60s must write: %+v", got)
	}
}

func TestSnapshot_RegistryAcrossReplicas(t *testing.T) {
	ln := newBehavioralRedisServer(t)
	withRedis := func(cfg *Config) { cfg.Redis = &RedisConfig{Address: ln.Addr().String()} }
	a := newOIDCGateway(t, withRedis)
	b := newOIDCGateway(t, func(cfg *Config) {
		withRedis(cfg)
		cfg.OIDC.Issuer = a.cfg.OIDC.Issuer
	})
	if rec := a.chat(t, a.token(t, nil)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	users, _ := b.gw.auth.snapshot()
	u, ok := findUserSummary(users, "oidc:alice@x.com")
	if !ok || u.source != "oidc" || u.limits.RequestsPerMinute != 50 {
		t.Fatalf("replica B must list the user from the registry: %+v (found %v)", u, ok)
	}
}

func TestSnapshot_RegistryHidesStaleAndUnknownGroups(t *testing.T) {
	ln := newBehavioralRedisServer(t)
	fx := newOIDCGateway(t, func(cfg *Config) { cfg.Redis = &RedisConfig{Address: ln.Addr().String()} })
	now := fx.gw.auth.nowFn().Unix()
	stale := now - int64(oidcRegistryRetention/time.Second) - 1
	for name, rec := range map[string]string{
		"oidc:stale@x.com":   `{"identity":"stale@x.com","groups":["default"],"lastSeen":` + itoa(stale) + `}`,
		"oidc:gone@x.com":    `{"identity":"gone@x.com","groups":["removed"],"lastSeen":` + itoa(now) + `}`,
		"oidc:current@x.com": `{"identity":"current@x.com","groups":["default"],"lastSeen":` + itoa(now) + `}`,
	} {
		if _, err := fx.gw.redisClient.do("HSET", oidcRegistryKey, name, rec); err != nil {
			t.Fatal(err)
		}
	}
	users, _ := fx.gw.auth.snapshot()
	if _, ok := findUserSummary(users, "oidc:current@x.com"); !ok {
		t.Fatal("current record missing")
	}
	for _, hidden := range []string{"oidc:stale@x.com", "oidc:gone@x.com"} {
		if _, ok := findUserSummary(users, hidden); ok {
			t.Fatalf("%s must be hidden", hidden)
		}
	}
}

func TestSnapshot_NoRedis(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	if fx.gw.auth.oidcRegistry != nil {
		t.Fatal("no registry without redis")
	}
	fx.chat(t, fx.token(t, nil))
	users, _ := fx.gw.auth.snapshot()
	if _, ok := findUserSummary(users, "oidc:alice@x.com"); !ok {
		t.Fatal("in-memory virtual user missing")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSnapshot_RegistryHidesRenamedOverride(t *testing.T) {
	ln := newBehavioralRedisServer(t)
	fx := newOIDCGateway(t, func(cfg *Config) { cfg.Redis = &RedisConfig{Address: ln.Addr().String()} })
	now := fx.gw.auth.nowFn().Unix()
	put := func(name, identity string) {
		t.Helper()
		rec := `{"identity":"` + identity + `","groups":["default"],"lastSeen":` + itoa(now) + `}`
		if _, err := fx.gw.redisClient.do("HSET", oidcRegistryKey, name, rec); err != nil {
			t.Fatal(err)
		}
	}
	put("alice-old", "alice@x.com")
	put("oidc:bob@x.com", "bob@x.com")
	put("bob-old", "bob@x.com")
	if err := fx.gw.auth.replaceFileUsers([]*UserConfig{{Name: "alice-new", OIDCIdentity: "alice@x.com"}}); err != nil {
		t.Fatal(err)
	}
	put("alice-new", "alice@x.com")
	reg := fx.gw.auth.oidcRegistry
	reg.mu.Lock()
	reg.cached = nil
	reg.mu.Unlock()
	users, _ := fx.gw.auth.snapshot()
	for name, want := range map[string]bool{
		"alice-old":      false,
		"alice-new":      true,
		"oidc:bob@x.com": true,
		"bob-old":        false,
	} {
		if _, ok := findUserSummary(users, name); ok != want {
			t.Errorf("%s listed = %v, want %v", name, ok, want)
		}
	}
}

// More records than one HGETALL reply can carry (512) still load, and the
// stale ones are pruned.
func TestRegistry_LoadsAndPrunesPastOneReply(t *testing.T) {
	r, client, clock := newRegistryFixture(t)
	const n = 600
	stale := clock.Now().Add(-oidcRegistryRetention - time.Hour).Unix()
	fresh := clock.Now().Unix()
	for i := 0; i < n; i++ {
		seen := fresh
		if i%2 == 0 {
			seen = stale
		}
		rec := fmt.Sprintf(`{"identity":"u%d@x.com","groups":["default"],"lastSeen":%d}`, i, seen)
		if _, err := client.do("HSET", oidcRegistryKey, fmt.Sprintf("oidc:u%d@x.com", i), rec); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := r.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(recs) != n/2 {
		t.Fatalf("loaded %d records, want %d", len(recs), n/2)
	}
	left, err := client.do("HLEN", oidcRegistryKey)
	if err != nil {
		t.Fatal(err)
	}
	if left != int64(n/2) {
		t.Fatalf("HLEN after prune = %v, want %d", left, n/2)
	}
}

func TestRegistry_ScanFailures(t *testing.T) {
	const overrun = 2000
	bigPage := func() []byte {
		var b strings.Builder
		b.WriteString("*2\r\n$1\r\n1\r\n*1024\r\n")
		for i := 0; i < 512; i++ {
			f := fmt.Sprintf("oidc:u%d", i)
			fmt.Fprintf(&b, "$%d\r\n%s\r\n$2\r\n{}\r\n", len(f), f)
		}
		return []byte(b.String())
	}()
	tests := []struct {
		reply   func(calls int) []byte
		name    string
		wantErr string
	}{
		{name: "error reply", wantErr: "boom", reply: func(int) []byte { return []byte("-ERR boom\r\n") }},
		{name: "not an array", wantErr: "malformed", reply: func(int) []byte { return []byte(":1\r\n") }},
		{name: "one element", wantErr: "malformed", reply: func(int) []byte { return []byte("*1\r\n$1\r\n0\r\n") }},
		{name: "null cursor", wantErr: "malformed", reply: func(int) []byte { return []byte("*2\r\n$-1\r\n*0\r\n") }},
		{name: "cursor never returns to 0", wantErr: "pages", reply: func(int) []byte { return []byte("*2\r\n$1\r\n1\r\n*0\r\n") }},
		{name: "full pages hit the item cap", wantErr: "records", reply: func(calls int) []byte {
			if calls > overrun {
				return []byte("-ERR test overrun\r\n")
			}
			return bigPage
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, srv := newBehavioralRedisServerAndHandle(t)
			calls := 0
			srv.mu.Lock()
			srv.hscanReply = func([]string) []byte { calls++; return tt.reply(calls) }
			srv.mu.Unlock()
			client, err := buildRedisClient(&RedisConfig{Address: ln.Addr().String()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			r := newOIDCRegistry(client, newFakeClock().Now, func(f func()) { f() }, func(string, ...any) {}, 4*oidcDefaultMaxUsers)
			recs, err := r.load()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if recs != nil {
				t.Fatalf("records = %d, want none on a failed first read", len(recs))
			}
		})
	}
}

// HSCAN may return a field twice; the record appears once.
func TestRegistry_ScanDuplicateField(t *testing.T) {
	ln, srv := newBehavioralRedisServerAndHandle(t)
	rec := `{"identity":"a@x.com","groups":["default"],"lastSeen":%d}`
	srv.mu.Lock()
	srv.hscanReply = func(args []string) []byte {
		next := "7"
		if args[2] != "0" {
			next = "0"
		}
		v := fmt.Sprintf(rec, newFakeClock().Now().Unix())
		return []byte(fmt.Sprintf("*2\r\n$1\r\n%s\r\n*2\r\n$12\r\noidc:a@x.com\r\n$%d\r\n%s\r\n", next, len(v), v))
	}
	srv.mu.Unlock()
	client, err := buildRedisClient(&RedisConfig{Address: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	r := newOIDCRegistry(client, newFakeClock().Now, func(f func()) { f() }, func(string, ...any) {}, 4*oidcDefaultMaxUsers)
	recs, err := r.load()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %d, err = %v, want 1 record", len(recs), err)
	}
}
