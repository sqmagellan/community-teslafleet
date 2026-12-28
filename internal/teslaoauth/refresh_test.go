package teslaoauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// authServer rotates refresh tokens like Tesla: each is good for one
// redemption, and replaying a spent one is rejected.
type authServer struct {
	mu       sync.Mutex
	valid    string
	issued   atomic.Int32
	replays  atomic.Int32
	requests atomic.Int32
	down     atomic.Bool
	started  chan struct{} // receives when a request arrives
	hold     chan struct{} // if set, requests wait until it is closed
	url      string
}

func newAuthServer(t *testing.T) *authServer {
	t.Helper()
	a := &authServer{valid: "seed", started: make(chan struct{}, 1000)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.requests.Add(1)
		a.started <- struct{}{}
		if a.hold != nil {
			<-a.hold
		}
		if a.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.FormValue("refresh_token") != a.valid {
			a.replays.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := a.issued.Add(1)
		a.valid = fmt.Sprintf("refresh-%d", n)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("access-%d", n), "refresh_token": a.valid, "expires_in": 28800,
		})
	}))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

// manager returns a TokenManager holding access-1, and its token file.
func (a *authServer) manager(t *testing.T) (*TokenManager, string) {
	t.Helper()
	cache := filepath.Join(t.TempDir(), "refresh_token")
	tm := NewTokenManager(a.url, "/oauth2/v3", "client", "", "seed", cache, nil)
	if tok, err := tm.Token(); err != nil || tok != "access-1" {
		t.Fatalf("first token = %q, %v", tok, err)
	}
	<-a.started
	return tm, cache
}

// expireIn moves the access token's expiry, and with it the early refresh.
func (t *TokenManager) expireIn(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expiry = time.Now().Add(d)
	t.refreshAt = t.expiry.Add(-refreshLead)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// run starts keepFresh and returns a stop that fails the test if it lingers.
func run(t *testing.T, tm *TokenManager) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); tm.keepFresh(ctx, 2*time.Millisecond) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("KeepFresh did not return after its context ended")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestRefreshIsScheduledBeforeExpiry(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	tm.mu.Lock()
	lead := tm.expiry.Sub(tm.refreshAt)
	tm.mu.Unlock()
	if lead != 10*time.Minute {
		t.Errorf("refresh is due %s before expiry, want 10m", lead)
	}
}

func TestKeepFreshRenewsOnceWhenDue(t *testing.T) {
	a := newAuthServer(t)
	tm, cache := a.manager(t)
	run(t, tm)

	time.Sleep(30 * time.Millisecond)
	if n := a.requests.Load(); n != 1 {
		t.Fatalf("refreshed a token with 8 h left (%d requests)", n)
	}
	tm.expireIn(9 * time.Minute)
	eventually(t, "early refresh", func() bool { return a.issued.Load() == 2 })
	eventually(t, "new token in use", func() bool { tok, _ := tm.Token(); return tok == "access-2" })
	time.Sleep(30 * time.Millisecond)
	if n := a.requests.Load(); n != 2 {
		t.Errorf("%d requests, want 2: one renewal per due token", n)
	}
	if b, _ := os.ReadFile(cache); string(b) != "refresh-2" {
		t.Errorf("token file holds %q, want the rotated refresh-2", b)
	}
}

// The point of refreshing early: a command during the refresh gets the token
// that is still valid, at once.
func TestTokenDoesNotWaitForAnEarlyRefresh(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	a.hold = make(chan struct{})
	tm.expireIn(9 * time.Minute)
	run(t, tm)
	<-a.started // the refresh is now waiting for auth.tesla.com

	got := make(chan string, 1)
	go func() { tok, _ := tm.Token(); got <- tok }()
	select {
	case tok := <-got:
		if tok != "access-1" {
			t.Errorf("token = %q, want the still valid access-1", tok)
		}
	case <-time.After(2 * time.Second):
		t.Error("Token waited for the background refresh")
	}
	close(a.hold)
	eventually(t, "refresh to finish", func() bool { tok, _ := tm.Token(); return tok == "access-2" })
}

// Commands that need a new token while the background is fetching one must wait
// for it. A second redemption would replay a spent refresh token.
func TestBackgroundAndOnDemandShareOneRedemption(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	a.hold = make(chan struct{})
	tm.expireIn(9 * time.Minute)
	run(t, tm)
	<-a.started
	tm.InvalidateAccess("access-1") // Tesla answered 401 to a command

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if tok, err := tm.Token(); err != nil || tok != "access-2" {
				t.Errorf("token = %q, %v; want access-2", tok, err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(a.hold)
	wg.Wait()
	if n, r := a.issued.Load(), a.replays.Load(); n != 2 || r != 0 {
		t.Errorf("issued %d, replayed %d; want 2 and 0", n, r)
	}
}

func TestConcurrentUseNeverReplaysARefreshToken(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	run(t, tm)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			for j := range 40 {
				tok, err := tm.Token()
				if err != nil {
					t.Errorf("Token: %v", err)
					return
				}
				switch (i + j) % 5 {
				case 0:
					tm.InvalidateAccess(tok)
				case 1:
					tm.expireIn(9 * time.Minute)
				}
			}
		})
	}
	wg.Wait()
	if n := a.replays.Load(); n != 0 {
		t.Errorf("%d spent refresh tokens were redeemed again", n)
	}
}

// One failed early refresh is not a broken credential; an expired token that
// cannot be replaced is.
func TestEarlyRefreshFailure(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	a.down.Store(true)
	tm.expireIn(9 * time.Minute)
	if err := tm.refreshAhead(); err == nil {
		t.Fatal("no error with the auth server down")
	}
	if s := tm.Status(); s != "ok" {
		t.Errorf("status = %q while the current token still works", s)
	}
	if tok, err := tm.Token(); err != nil || tok != "access-1" {
		t.Errorf("token = %q, %v", tok, err)
	}

	tm.expireIn(0)
	_ = tm.refreshAhead()
	if s := tm.Status(); !strings.HasPrefix(s, "refresh failing") {
		t.Errorf("status = %q with an expired token", s)
	}
	a.down.Store(false)
	if err := tm.refreshAhead(); err != nil {
		t.Fatal(err)
	}
	if s := tm.Status(); s != "ok" {
		t.Errorf("status = %q after recovery", s)
	}
}

func TestKeepFreshBacksOff(t *testing.T) {
	a := newAuthServer(t)
	tm, _ := a.manager(t)
	a.down.Store(true)
	tm.expireIn(9 * time.Minute)
	run(t, tm) // attempts at about 2, 6, 14, 30, 62, 126 ms
	time.Sleep(100 * time.Millisecond)
	if n := a.requests.Load() - 1; n < 2 || n > 8 {
		t.Errorf("%d attempts in 100 ms, want a handful with growing pauses", n)
	}
}

// Nothing to renew: no token yet, or a new refresh token was just pasted in.
func TestKeepFreshLeavesTheFirstRefreshToToken(t *testing.T) {
	a := newAuthServer(t)
	tm := NewTokenManager(a.url, "/oauth2/v3", "client", "", "seed", "", nil)
	run(t, tm)
	time.Sleep(20 * time.Millisecond)
	if n := a.requests.Load(); n != 0 {
		t.Errorf("%d requests before anyone asked for a token", n)
	}
}

// Adopt must win over a redemption of the token it replaces.
func TestAdoptDuringARefresh(t *testing.T) {
	a := newAuthServer(t)
	tm, cache := a.manager(t)
	a.hold = make(chan struct{})
	tm.expireIn(9 * time.Minute)
	run(t, tm)
	<-a.started
	done := make(chan error, 1)
	go func() { done <- tm.Adopt("pasted") }()
	time.Sleep(10 * time.Millisecond)
	close(a.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := tm.RefreshToken(); got != "pasted" {
		t.Errorf("refresh token = %q, want pasted", got)
	}
	if b, _ := os.ReadFile(cache); string(b) != "pasted" {
		t.Errorf("token file holds %q, want pasted", b)
	}
}

// Stopping mid-refresh must not lose the token Tesla just rotated to.
func TestShutdownWaitsForAnEarlyRefresh(t *testing.T) {
	a := newAuthServer(t)
	tm, cache := a.manager(t)
	a.hold = make(chan struct{})
	tm.expireIn(9 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	go tm.keepFresh(ctx, 2*time.Millisecond)
	<-a.started
	cancel()

	short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if err := tm.Shutdown(short); err == nil {
		t.Error("Shutdown returned while a redemption was in progress")
	}
	close(a.hold)
	if err := tm.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cache); string(b) != "refresh-2" {
		t.Errorf("token file holds %q after shutdown, want refresh-2", b)
	}
	if _, err := tm.Token(); err == nil {
		t.Error("Token worked after shutdown")
	}
	tm.expireIn(0)
	if err := tm.refreshAhead(); err != nil || a.requests.Load() != 2 {
		t.Errorf("refresh after shutdown: err %v, %d requests", err, a.requests.Load())
	}
}
