package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/autoenroll"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/config"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/enroll"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/events"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/hosts"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/ingest"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/memstore"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/registry"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/sealed"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/snapshots"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEnrollUnreachable(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{status.Error(codes.Unavailable, "name resolver error: produced zero addresses"), true},
		{fmt.Errorf("sender: auto-enroll: %w", status.Error(codes.Unavailable, "connection refused")), true},
		{fmt.Errorf("sender: enroll: %w", status.Error(codes.DeadlineExceeded, "x")), true},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), true},
		{status.Error(codes.ResourceExhausted, "x"), true},
		{status.Error(codes.Unauthenticated, "bad key"), false},
		{status.Error(codes.PermissionDenied, "network not allowed"), false},
		{status.Error(codes.InvalidArgument, "x"), false},
		{errors.New("config: auto_enroll.key_file: missing"), false},
		{context.Canceled, false},
	} {
		if got := enrollUnreachable(c.err); got != c.want {
			t.Errorf("enrollUnreachable(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// An agent started while the ingest edge is unreachable (VPN down) keeps
// retrying and enrolls once the edge comes up; a refusal is not retried.
func TestEnrollUntilReachable(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the sender's own retries")
	}
	oldMin, oldMax := enrollRetryMin, enrollRetryMax
	enrollRetryMin, enrollRetryMax = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { enrollRetryMin, enrollRetryMax = oldMin, oldMax })
	logs := &syncBuf{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// Reserve a port, then leave it closed: the edge is "offline".
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	mem := memstore.New()
	env, _ := sealed.NewEnvelope(make([]byte, 32))
	auto := autoenroll.New(mem, env)
	ctx := context.Background()
	const tenant = "0190f7c2-6a3e-7c1a-9b2e-2f6f9d1b4c55"
	actor := autoenroll.Actor{Kind: "user", ID: "u1"}
	_, _ = auto.SetEnabled(ctx, tenant, actor, true)
	k, secret, err := auto.CreateKey(ctx, tenant, actor, autoenroll.KeyInput{Name: "lo", AllowedCIDRs: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "auto.key")
	_ = os.WriteFile(keyFile, []byte(secret), 0o600)
	cfg := config.DefaultAgent()
	cfg.IngestEndpoint, cfg.Insecure = addr, true
	cfg.CredentialFile = filepath.Join(dir, "cred")
	cfg.StateFile = filepath.Join(dir, "state")
	cfg.AutoEnroll = config.AgentAutoEnroll{KeyID: k.KeyID, KeyFile: keyFile}
	cfg.TokenFile = filepath.Join(dir, "enrollment.token")

	done := make(chan error, 1)
	d := New(cfg, "4.14.1")
	go func() { done <- d.enrollUntilReachable(ctx, store.Identity{Hostname: "vpn-laptop", HardwareUUID: "u9"}) }()

	// Wait until the daemon has given up on one round and is backing off.
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(logs.String(), "unreachable (attempt 1)") {
		select {
		case err := <-done:
			t.Fatalf("enroll returned while the edge was down: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("no retry logged")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The VPN comes up: the edge listens on the same address.
	srv := ingest.New(enroll.New(mem, env), snapshots.New(mem, hosts.New(mem), events.HubPublisher{}), registry.NewMemory(), mem, 0, "d").WithAutoEnroll(auto)
	gs := ingest.NewGRPCServer(srv)
	lis, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("enroll after the edge came up: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("did not enroll after the edge came up")
	}
	if _, _, ok := d.Credentials(); !ok {
		t.Fatal("credential not persisted")
	}

	// A wrong key is refused at once, not retried.
	c := cfg
	c.CredentialFile = filepath.Join(t.TempDir(), "cred")
	bad := filepath.Join(t.TempDir(), "k")
	_ = os.WriteFile(bad, []byte("aks_wrong"), 0o600)
	c.AutoEnroll.KeyFile = bad
	start := time.Now()
	if err := New(c, "4.14.1").enrollUntilReachable(ctx, store.Identity{Hostname: "h3"}); err == nil || enrollUnreachable(err) {
		t.Fatalf("wrong key: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("refusal took %s; it was retried", time.Since(start))
	}

	// Cancellation stops the wait.
	c2 := cfg
	c2.IngestEndpoint = "127.0.0.1:1"
	c2.CredentialFile = filepath.Join(t.TempDir(), "cred")
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := New(c2, "4.14.1").enrollUntilReachable(cctx, store.Identity{Hostname: "h4"}); !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}
