package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
)

// TestOperatorLockoutSurvivesXFFRotation is the headline regression for the
// X-Forwarded-For lockout evasion (the 9router CVE-2026-55501 / Echo
// CVE-2026-118653 defect class): on a directly exposed instance with no
// trusted proxies configured, an attacker rotates the header per wrong guess
// to mint a fresh failure bucket per attempt. The throttle must key on the
// socket peer, so the escalating lockout still fires, the bounded failure
// table holds ONE entry for the flood, and the credential decision is never
// relaxed. Before the fix the rightmost header element was the key, so every
// rotated value answered 401 forever and the table grew one entry per guess.
func TestOperatorLockoutSurvivesXFFRotation(t *testing.T) {
	const token = "operator-fixture-credential"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	gate := newOperatorGate(token, nil)
	h := protectOperatorRequests(next, gate)
	const peer = "192.0.2.10:4444"
	guess := func(i int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = peer
		r.Header.Set("Authorization", "Bearer wrong-guess-"+strconv.Itoa(i))
		// A fresh attacker-chosen key per attempt, the exact rotation the
		// advisories describe.
		r.Header.Set("X-Forwarded-For", "10.0.0."+strconv.Itoa(i%250+1))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for i := range authFailureThreshold {
		if w := guess(i); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: status=%d want=%d", i+1, w.Code, http.StatusUnauthorized)
		}
	}
	// Past the threshold every rotated guess is locked out on the socket
	// peer, with the coarse Retry-After the lockout contract promises.
	for i := authFailureThreshold; i < authFailureThreshold+3; i++ {
		w := guess(i)
		retryAfter, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if w.Code != http.StatusTooManyRequests || err != nil || retryAfter < 1 || retryAfter > int(authLockoutMax.Seconds()) {
			t.Fatalf("rotating XFF evaded the lockout: guess %d status=%d retry-after=%q, want 429 with a bounded Retry-After",
				i+1, w.Code, w.Header().Get("Retry-After"))
		}
	}
	// Keep flooding with distinct header values: the table stays at one
	// entry (the peer), never one entry per rotated value.
	for i := authFailureThreshold + 3; i < 64; i++ {
		if w := guess(i); w.Code != http.StatusTooManyRequests {
			t.Fatalf("flood guess %d: status=%d want=429", i+1, w.Code)
		}
	}
	gate.limiter.mu.Lock()
	size := len(gate.limiter.entries)
	_, held := gate.limiter.entries["192.0.2.10"]
	gate.limiter.mu.Unlock()
	if size != 1 || !held {
		t.Fatalf("rotation flood holds %d entries (peer tracked=%v), want exactly the one socket-peer entry", size, held)
	}
}

// TestOperatorLockoutXFFCannotBurnAnotherSource is the victim framing of the
// same defect: a directly connected attacker names a victim address in
// X-Forwarded-For on every wrong guess. The victim's own bucket must stay
// untouched - the attacker cannot arm a lockout against someone else, and
// cannot hide its own flood behind the victim's key.
func TestOperatorLockoutXFFCannotBurnAnotherSource(t *testing.T) {
	const token = "operator-fixture-credential"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	gate := newOperatorGate(token, nil)
	h := protectOperatorRequests(next, gate)
	const victim = "198.51.100.7"
	// The attacker floods from its own socket address, naming the victim.
	for i := range 2 * authFailureThreshold {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = "192.0.2.10:4444"
		r.Header.Set("Authorization", "Bearer wrong-guess-"+strconv.Itoa(i))
		r.Header.Set("X-Forwarded-For", victim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if i >= authFailureThreshold && w.Code != http.StatusTooManyRequests {
			t.Fatalf("attacker guess %d: status=%d want=429 on its own socket peer", i+1, w.Code)
		}
	}
	// The victim, connecting directly, still has its full failure budget:
	// threshold-1 wrong guesses stay plain 401s, and the correct credential
	// is admission.
	for i := range authFailureThreshold - 1 {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = victim + ":5555"
		r.Header.Set("Authorization", "Bearer victim-wrong-"+strconv.Itoa(i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("victim guess %d: status=%d want=401 (the attacker must not burn the victim's budget)", i+1, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
	r.RemoteAddr = victim + ":5555"
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("victim correct credential: status=%d want=204", w.Code)
	}
}

// trustedPrefixList derives a static resolver's prefixes from the one config
// parse owner, so the tests and the load boundary cannot drift apart.
func trustedPrefixList(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	out := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		prefix, err := config.ParseOperatorTrustedProxy(entry)
		if err != nil {
			t.Fatalf("parse trust entry %q: %v", entry, err)
		}
		out = append(out, prefix)
	}
	return out
}

// TestOperatorLockoutTrustedProxyIsolatesClients is the behind-ingress half
// of the fix: with the loopback hop configured as trusted, distinct clients
// in X-Forwarded-For keep distinct failure budgets through BOTH gate callers
// (the request gate and the session handshake), a correct credential clears
// only its own client's budget, and one client's lockout never touches
// another.
func TestOperatorLockoutTrustedProxyIsolatesClients(t *testing.T) {
	const token = "operator-fixture-credential"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	trusted := trustedPrefixList(t, "127.0.0.1/32", "::1/128")
	gate := newOperatorGate(token, func() []netip.Prefix { return trusted })
	h := protectOperatorRequests(next, gate)
	guess := func(client, credential string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-For", client)
		r.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const clientA = "198.51.100.7"
	const clientB = "203.0.113.9"
	for i := range authFailureThreshold {
		if w := guess(clientA, "wrong-"+strconv.Itoa(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("client A failure %d: status=%d want=401", i+1, w.Code)
		}
	}
	if w := guess(clientA, "wrong-locked"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("client A locked guess: status=%d want=429", w.Code)
	}
	// Client B is unaffected by A's lockout.
	for i := range authFailureThreshold - 1 {
		if w := guess(clientB, "wrong-"+strconv.Itoa(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("client B failure %d: status=%d want=401 (A's lockout must not touch B)", i+1, w.Code)
		}
	}
	// B's correct credential is admission and clears only B's budget.
	if w := guess(clientB, token); w.Code != http.StatusNoContent {
		t.Fatalf("client B correct credential: status=%d want=204", w.Code)
	}
	// A's correct credential is admission even during its lockout, and
	// clears A's budget.
	if w := guess(clientA, token); w.Code != http.StatusNoContent {
		t.Fatalf("client A correct credential during lockout: status=%d want=204", w.Code)
	}
	for i := range authFailureThreshold - 1 {
		if w := guess(clientA, "again-"+strconv.Itoa(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("client A post-reset failure %d: status=%d want=401", i+1, w.Code)
		}
	}
	// B's budget was cleared too: a full fresh round of wrong guesses stays
	// 401 until its OWN threshold crossing, then its own lockout arms.
	for i := range authFailureThreshold {
		if w := guess(clientB, "fresh-"+strconv.Itoa(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("client B fresh failure %d: status=%d want=401", i+1, w.Code)
		}
	}
	if w := guess(clientB, "fresh-locked"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("client B locked guess: status=%d want=429", w.Code)
	}
	// The session handshake (the gate's second clientIP caller) keys the
	// same way: a third client locks and clears independently.
	session := func(client, credential string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://proxy.example/session", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-For", client)
		r.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		gate.handleOperatorSession(w, r)
		return w
	}
	const clientC = "192.0.2.55"
	for i := range authFailureThreshold {
		if w := session(clientC, "wrong-"+strconv.Itoa(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("session client C failure %d: status=%d want=401", i+1, w.Code)
		}
	}
	if w := session(clientC, "wrong-locked"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("session client C locked guess: status=%d want=429", w.Code)
	}
	if w := session(clientC, token); w.Code != http.StatusNoContent {
		t.Fatalf("session client C correct credential: status=%d want=204", w.Code)
	}
	if w := session(clientC, "after-clear"); w.Code != http.StatusUnauthorized {
		t.Fatalf("session client C after clear: status=%d want=401", w.Code)
	}
}

// TestOperatorGateInProcessRequestKeysOnInvalid pins the MCP in-process path:
// synthesized requests carry an empty RemoteAddr and must keep sharing the
// one deterministic "invalid" bucket for both success and failure, exactly
// as before the trust model existed.
func TestOperatorGateInProcessRequestKeysOnInvalid(t *testing.T) {
	const token = "operator-fixture-credential"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	trusted := trustedPrefixList(t, "127.0.0.1/32")
	gate := newOperatorGate(token, func() []netip.Prefix { return trusted })
	h := protectOperatorRequests(next, gate)
	now := time.Now()
	for range authFailureThreshold {
		gate.limiter.failure("invalid", now)
	}
	inProcess := func(credential string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = ""
		r.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// A valid Bearer is admission even on the locked shared bucket, and
	// clears it.
	if w := inProcess(token); w.Code != http.StatusNoContent {
		t.Fatalf("in-process valid bearer: status=%d want=204", w.Code)
	}
	gate.limiter.mu.Lock()
	_, held := gate.limiter.entries["invalid"]
	gate.limiter.mu.Unlock()
	if held {
		t.Fatal("in-process success did not clear the shared invalid bucket")
	}
	// A wrong in-process guess counts on the same shared bucket.
	if w := inProcess("wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("in-process wrong bearer: status=%d want=401", w.Code)
	}
	gate.limiter.mu.Lock()
	state := gate.limiter.entries["invalid"]
	gate.limiter.mu.Unlock()
	if state == nil || state.failures != 1 {
		t.Fatalf("in-process failure keyed elsewhere: state=%+v", state)
	}
}

// TestTrustedProxyPassThroughIsADocumentedLimitation pins the residual the
// origin cannot code around (RFC 7239 section 8.1): a LISTED hop that
// forwards a client-supplied X-Forwarded-For without appending lets the
// caller choose its key. Trust must match reality; the deployment docs carry
// the obligation, and this test names the behavior so a future change cannot
// silently pretend to detect it.
func TestTrustedProxyPassThroughIsADocumentedLimitation(t *testing.T) {
	trusted := trustedPrefixList(t, "127.0.0.1/32")
	r := httptest.NewRequest(http.MethodGet, "/metrics/bootstrap", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	// The trusted hop passed the client's header through untouched: no
	// appended element, so the client-supplied address is the key.
	r.Header.Set("X-Forwarded-For", "10.9.9.9")
	if got := clientIP(r, trusted); got != "10.9.9.9" {
		t.Fatalf("pass-through hop: clientIP = %q, want the client-supplied 10.9.9.9 (documented limitation)", got)
	}
}

// TestOperatorTrustedProxiesHotReload proves the live-read wiring: the SAME
// gate changes key derivation when a reload swaps the trust list, without a
// restart and without a restart_required report; an invalid reload keeps the
// running list; clearing the list restores default deny. Lockout state
// survives the reload (the throttle is not reset by config changes).
func TestOperatorTrustedProxiesHotReload(t *testing.T) {
	liveReloadFixture(t)
	const token = "operator-fixture-credential"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	gate := newOperatorGate(token, newTrustedProxiesResolver())
	h := protectOperatorRequests(next, gate)
	guess := func(xff, credential string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://proxy.example/metrics/bootstrap", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		r.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	writeConfig := func(raw string) {
		t.Helper()
		if err := os.WriteFile(liveConfigPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Boot default: empty trust list. The loopback peer keys directly, so
	// rotating XFF cannot escape the lockout.
	for i := range authFailureThreshold {
		if w := guess("10.0.0."+strconv.Itoa(i+1), "wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("boot failure %d: status=%d want=401", i+1, w.Code)
		}
	}
	if w := guess("10.0.0.99", "wrong"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("boot locked guess: status=%d want=429", w.Code)
	}
	// Hot-reload a trust list: the same gate now resolves clients behind
	// the loopback hop.
	writeConfig("operator_trusted_proxies:\n  - 127.0.0.1/32\n")
	skipped, err := reloadConfig()
	if err != nil {
		t.Fatalf("reload with a trust list: %v", err)
	}
	if slices.Contains(skipped, "operator_trusted_proxies") {
		t.Fatalf("operator_trusted_proxies reported restart_required: %v", skipped)
	}
	for i := range authFailureThreshold {
		if w := guess("198.51.100.7", "wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("trusted client failure %d: status=%d want=401 (the peer lockout must not answer for a resolved client)", i+1, w.Code)
		}
	}
	if w := guess("198.51.100.7", "wrong"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("trusted client locked guess: status=%d want=429", w.Code)
	}
	// The peer bucket survives the reload: a headerless request still keys
	// the locked socket peer.
	if w := guess("", "wrong"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("headerless request after reload: status=%d want=429 on the surviving peer bucket", w.Code)
	}
	// An invalid reload keeps the running trust list (fail-closed).
	writeConfig("operator_trusted_proxies:\n  - 127.0.0.1/32\n  - garbage\n")
	if _, err := reloadConfig(); err == nil {
		t.Fatal("reload accepted an invalid trust list")
	}
	if w := guess("203.0.113.9", "wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("after invalid reload: status=%d want=401 (the running trust list must survive)", w.Code)
	}
	// Clearing the list hot-applies default deny again: the header is
	// ignored and the locked peer bucket answers.
	writeConfig("operator_trusted_proxies: []\n")
	if _, err := reloadConfig(); err != nil {
		t.Fatalf("reload clearing the trust list: %v", err)
	}
	if w := guess("203.0.113.9", "wrong"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("after clearing the list: status=%d want=429 on the socket peer", w.Code)
	}
}

// TestTrustedProxiesResolverConcurrentReload races the gate's live read
// against reload-style snapshot publication: every read observes one whole
// published list (never a half-applied swap), and the pointer-keyed cache
// stays coherent under the existing liveMu.
func TestTrustedProxiesResolverConcurrentReload(t *testing.T) {
	liveReloadFixture(t)
	resolver := newTrustedProxiesResolver()
	withTrust := config.Default()
	withTrust.OperatorTrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	// Publish exactly like reloadConfigLocked: a fresh clone under liveMu.
	publish := func(c *config.Config) {
		liveMu.Lock()
		liveCfg = c.Clone()
		liveMu.Unlock()
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				prefixes := resolver()
				if len(prefixes) != 0 && len(prefixes) != 2 {
					t.Errorf("resolver returned a partial list of %d prefixes", len(prefixes))
					return
				}
			}
		}()
	}
	for i := range 50 {
		if i%2 == 0 {
			publish(withTrust)
		} else {
			publish(config.Default())
		}
	}
	wg.Wait()
}
