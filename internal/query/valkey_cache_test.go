package query

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeValkeyServer struct {
	ln       net.Listener
	password string
	mu       sync.Mutex
	store    map[string]string
	lastTTL  map[string]string
	authSeen bool
}

func startFakeValkeyServer(t *testing.T, password string) *fakeValkeyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake valkey: %v", err)
	}
	s := &fakeValkeyServer{
		ln:       ln,
		password: password,
		store:    make(map[string]string),
		lastTTL:  make(map[string]string),
	}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *fakeValkeyServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeValkeyServer) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	authed := s.password == ""
	for {
		args, err := readTestRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "AUTH":
			if len(args) >= 2 && args[1] == s.password {
				authed = true
				s.mu.Lock()
				s.authSeen = true
				s.mu.Unlock()
				_, _ = w.WriteString("+OK\r\n")
			} else {
				_, _ = w.WriteString("-ERR invalid password\r\n")
			}
		case "PING":
			if !authed {
				_, _ = w.WriteString("-NOAUTH Authentication required\r\n")
			} else {
				_, _ = w.WriteString("+PONG\r\n")
			}
		case "SET":
			if !authed {
				_, _ = w.WriteString("-NOAUTH Authentication required\r\n")
				break
			}
			s.mu.Lock()
			s.store[args[1]] = args[2]
			if len(args) >= 5 && strings.ToUpper(args[3]) == "EX" {
				s.lastTTL[args[1]] = args[4]
			}
			s.mu.Unlock()
			_, _ = w.WriteString("+OK\r\n")
		case "GET":
			if !authed {
				_, _ = w.WriteString("-NOAUTH Authentication required\r\n")
				break
			}
			s.mu.Lock()
			val, ok := s.store[args[1]]
			s.mu.Unlock()
			if !ok {
				_, _ = w.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(val), val)
			}
		default:
			_, _ = w.WriteString("-ERR unknown command\r\n")
		}
		_ = w.Flush()
	}
}

func readTestRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array header, got %q", line)
	}
	var count int
	if _, err := fmt.Sscanf(line, "*%d", &count); err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for i := 0; i < count; i++ {
		val, err := readRESPValue(r)
		if err != nil {
			return nil, err
		}
		b, _ := val.([]byte)
		args = append(args, string(b))
	}
	return args, nil
}

func TestParseValkeyAddressAndL2Client(t *testing.T) {
	addr, pass, err := parseValkeyAddress("valkey://:secret1@valkey.strata.svc:6379", "fallback")
	if err != nil || addr != "valkey.strata.svc:6379" || pass != "secret1" {
		t.Fatalf("parse url with auth: addr=%q pass=%q err=%v", addr, pass, err)
	}
	addr2, pass2, err := parseValkeyAddress("redis://valkey.local", "pw2")
	if err != nil || addr2 != "valkey.local:6379" || pass2 != "pw2" {
		t.Fatalf("parse url default port: addr=%q pass=%q err=%v", addr2, pass2, err)
	}

	srv := startFakeValkeyServer(t, "topsecret")
	t.Setenv("PREFETCH_CACHE_L2_URL", "valkey://"+srv.ln.Addr().String())
	t.Setenv("PREFETCH_CACHE_L2_PASSWORD", "topsecret")

	l2 := newValkeyL2CacheFromEnv()
	if l2 == nil {
		t.Fatal("expected configured valkeyL2Cache")
	}

	if _, err := l2.Ping(context.Background()); err != nil {
		t.Fatalf("Ping error: %v", err)
	}
	srv.mu.Lock()
	authSeen := srv.authSeen
	srv.mu.Unlock()
	if !authSeen {
		t.Fatal("expected AUTH command to be sent")
	}

	// Miss
	if _, _, hit, err := l2.Get(context.Background(), "missing"); err != nil || hit {
		t.Fatalf("expected miss, got hit=%v err=%v", hit, err)
	}

	// Set + Get hit
	err = l2.Set(context.Background(), "metric-k1", &CachedMetricResult{
		Payload:        []byte(`{"status":"success"}` + "\n"),
		StatusCode:     200,
		Prefetched:     true,
		Brain:          "event_llm",
		TemplateHash:   "tpl-l2",
		ExecDurationMs: 250,
	}, 45*time.Second)
	if err != nil {
		t.Fatalf("Set error: %v", err)
	}

	got, remTTL, hit, err := l2.Get(context.Background(), "metric-k1")
	if err != nil || !hit || got == nil || remTTL <= 0 {
		t.Fatalf("Get hit failed: got=%+v remTTL=%v hit=%v err=%v", got, remTTL, hit, err)
	}
	if !got.Prefetched || got.Brain != "event_llm" {
		t.Fatalf("unexpected entry fields: %+v", got)
	}

	tierStats := l2.TierStats(context.Background())
	if !tierStats.Enabled || !tierStats.Connected || tierStats.Backend != "valkey" {
		t.Fatalf("unexpected TierStats: %+v", tierStats)
	}

	// Unreachable host fails open and reports Connected=false
	bad := &valkeyL2Cache{addr: "127.0.0.1:1", timeout: 50 * time.Millisecond, maxEntryBytes: 1024}
	if _, _, hit, err := bad.Get(context.Background(), "k"); err == nil || hit {
		t.Fatalf("expected error + miss on unreachable valkey, got hit=%v err=%v", hit, err)
	}
	if stats := bad.TierStats(context.Background()); stats.Connected {
		t.Fatalf("expected Connected=false on unreachable valkey")
	}
}
