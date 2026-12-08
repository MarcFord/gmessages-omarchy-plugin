package daemon

import (
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/MarcFord/gmessages-omarchy-plugin/internal/store"
	"github.com/MarcFord/gmessages-omarchy-plugin/internal/wire"
)

// The shapes Google's rejections arrive in. The first two are bodies libgm
// wraps into request errors; the third is how libgm reports a 401 on the
// long poll.
var (
	errStaleCookies = errors.New("HTTP 401: 16: Request had invalid authentication credentials. " +
		"Expected OAuth 2 access token, login cookie or other valid authentication credential.")
	errSessionGone = errors.New(`HTTP 401: [["type.googleapis.com/google.rpc.ErrorInfo",` +
		`["SESSION_COOKIE_INVALID","googleapis.com"]]]`)
	errPollRejected = events.HTTPError{
		Action: "polling",
		Resp:   &http.Response{StatusCode: http.StatusUnauthorized},
	}
)

const (
	wantAuthError = "Google sign-in expired — pair again"
	wantAuthHint  = "Google no longer accepts this sign-in and the daemon will not pair again on its own. " +
		"Press \"Try again\" and confirm the emoji shown on your phone."
)

// newPairedTestDaemon is a daemon as it stands after a successful start: a
// stored session and a live client.
//
// Nothing here can reach Google or a real browser. The daemon is never
// connected, and HOME points at an empty directory, which is the only place
// DiscoverProfiles looks, so a cookie refresh really runs and really finds
// nothing.
func newPairedTestDaemon(t *testing.T) *Daemon {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	paths := &store.Paths{Data: t.TempDir(), Cache: t.TempDir(), Runtime: t.TempDir()}
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("token")
	auth.Browser = &gmproto.Device{}
	if err := paths.SaveSession(auth); err != nil {
		t.Fatal(err)
	}

	d := New(zerolog.Nop(), paths)
	d.mu.Lock()
	d.auth = auth
	d.client = libgm.NewClient(auth, nil, zerolog.Nop())
	d.paired = true
	d.status.State = wire.StateConnected
	d.mu.Unlock()
	return d
}

func sessionBytes(t *testing.T, d *Daemon) []byte {
	t.Helper()
	b, err := os.ReadFile(d.paths.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// assertSessionKept checks that a failure left the pairing alone, in memory
// and on disk, so that the user can pair again from the error screen.
func assertSessionKept(t *testing.T, d *Daemon, before []byte) {
	t.Helper()
	d.mu.RLock()
	paired, auth, client := d.paired, d.auth, d.client
	d.mu.RUnlock()
	if !paired {
		t.Error("the daemon forgot that it is paired")
	}
	// StartGaiaPairing refuses to run without these.
	if auth == nil || client == nil {
		t.Error("manual pairing needs the auth data and the client; one was dropped")
	}
	if auth == nil || string(auth.TachyonAuthToken) != "token" {
		t.Error("the auth token was changed or dropped")
	}
	if after := sessionBytes(t, d); string(after) != string(before) {
		t.Error("the stored session was changed or removed")
	}
}

// statusEvents drains the status events published so far.
func statusEvents(ch <-chan wire.Event) []wire.Status {
	var out []wire.Status
	for {
		select {
		case evt := <-ch:
			if evt.Event == wire.EventStatus {
				out = append(out, evt.Data.(wire.Status))
			}
		default:
			return out
		}
	}
}

// A dead session is what Google answers once it has torn the web session
// down. The daemon used to answer it by pairing again by itself, which made
// the phone prompt for a confirmation nobody had asked for.
func TestAuthRetryStopsAtInvalidSession(t *testing.T) {
	d := newPairedTestDaemon(t)
	before := sessionBytes(t, d)
	ch, cancel := d.Subscribe()
	defer cancel()

	calls := 0
	_, err := withAuthRetry(d, func() (struct{}, error) {
		calls++
		return struct{}{}, errSessionGone
	})
	if !errors.Is(err, errSessionGone) {
		t.Errorf("err = %v, want the original failure", err)
	}
	// Fresh cookies cannot revive a dead session, so there is nothing to
	// retry and no reason to read the browser.
	if calls != 1 {
		t.Errorf("op was called %d times, want 1", calls)
	}

	want := wire.Status{State: wire.StateError, PhoneOK: true, Error: wantAuthError, Hint: wantAuthHint}
	if got := d.Status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
	assertSessionKept(t, d, before)
	if n := len(statusEvents(ch)); n != 1 {
		t.Errorf("published %d status events, want 1", n)
	}
}

// An ordinary 401 gets the one automatic repair there is: fresh cookies,
// then a single retry. When that is not enough the daemon must stop there.
func TestAuthRetryTriesCookiesOnceThenStops(t *testing.T) {
	d := newPairedTestDaemon(t)
	before := sessionBytes(t, d)
	ch, cancel := d.Subscribe()
	defer cancel()

	calls := 0
	fail := func() (struct{}, error) {
		calls++
		return struct{}{}, errStaleCookies
	}
	if _, err := withAuthRetry(d, fail); !errors.Is(err, errStaleCookies) {
		t.Errorf("err = %v, want the original failure", err)
	}
	// The refresh really ran and found nothing. A retry only follows a
	// refresh that replaced the cookies, so op is not called again.
	if calls != 1 {
		t.Errorf("op was called %d times, want 1", calls)
	}
	d.cookies.mu.Lock()
	refreshedAt := d.cookies.last
	d.cookies.mu.Unlock()
	if refreshedAt.IsZero() {
		t.Error("the browser was never read")
	}

	want := wire.Status{State: wire.StateError, PhoneOK: true, Error: wantAuthError, Hint: wantAuthHint}
	if got := d.Status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
	assertSessionKept(t, d, before)
	if n := len(statusEvents(ch)); n != 1 {
		t.Errorf("published %d status events, want 1", n)
	}

	// A request that was already in flight can still fail after the error
	// is up. The refresh ran moments ago, so this one must not read the
	// browser again, retry, or publish the same status a second time.
	if _, err := withAuthRetry(d, fail); !errors.Is(err, errStaleCookies) {
		t.Errorf("err = %v, want the original failure", err)
	}
	if calls != 2 {
		t.Errorf("op was called %d times in total, want 2", calls)
	}
	d.cookies.mu.Lock()
	again := d.cookies.last
	d.cookies.mu.Unlock()
	if !again.Equal(refreshedAt) {
		t.Error("the browser was read a second time")
	}
	if n := len(statusEvents(ch)); n != 0 {
		t.Errorf("published %d more status events for the repeat, want 0", n)
	}
}

// Failures that are not about authentication are returned untouched: a
// phone timeout or a network blip must not be mistaken for stale cookies.
func TestAuthRetryLeavesOtherErrorsAlone(t *testing.T) {
	d := newPairedTestDaemon(t)
	ch, cancel := d.Subscribe()
	defer cancel()

	phoneTimeout := errors.New("phone did not respond to request in 1m0s")
	calls := 0
	_, err := withAuthRetry(d, func() (struct{}, error) {
		calls++
		return struct{}{}, phoneTimeout
	})
	if !errors.Is(err, phoneTimeout) || calls != 1 {
		t.Errorf("err = %v after %d calls, want the phone timeout after 1 call", err, calls)
	}
	if st := d.Status(); st.State != wire.StateConnected {
		t.Errorf("state = %q, want still connected", st.State)
	}
	if n := len(statusEvents(ch)); n != 0 {
		t.Errorf("published %d status events, want 0", n)
	}
}

// libgm stops its long poll after a 401 and reports it here rather than
// through withAuthRetry. This used to start a pairing in the background.
func TestListenFatalAuthErrorWaitsForUser(t *testing.T) {
	for name, err := range map[string]error{
		"long poll rejected":   errPollRejected,
		"token refresh failed": errors.New("failed to refresh auth token: " + errStaleCookies.Error()),
	} {
		t.Run(name, func(t *testing.T) {
			d := newPairedTestDaemon(t)
			before := sessionBytes(t, d)
			ch, cancel := d.Subscribe()
			defer cancel()

			d.handleEvent(&events.ListenFatalError{Error: err})
			want := wire.Status{State: wire.StateError, PhoneOK: true, Error: wantAuthError, Hint: wantAuthHint}
			if got := d.Status(); got != want {
				t.Errorf("status = %+v, want %+v", got, want)
			}
			assertSessionKept(t, d, before)

			// Reported again while the error is already up: nothing new for
			// the panel.
			d.handleEvent(&events.ListenFatalError{Error: err})
			if n := len(statusEvents(ch)); n != 1 {
				t.Errorf("published %d status events, want 1", n)
			}
		})
	}
}

// Other fatal errors keep their raw message and get no pairing hint.
func TestListenFatalOtherErrorStaysAsIs(t *testing.T) {
	d := newPairedTestDaemon(t)
	d.handleEvent(&events.ListenFatalError{Error: errors.New("connection reset by peer")})

	want := wire.Status{State: wire.StateError, PhoneOK: true, Error: "connection reset by peer"}
	if got := d.Status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
}

// libgm retries the long poll by itself after a temporary error. Those
// reconnects must keep working as before, and quietly: the panel is told
// once that the connection dropped and once that it is back.
func TestListenReconnectStaysSilent(t *testing.T) {
	// No client: the re-sync that follows a recovery must not be able to
	// reach the phone.
	paths := &store.Paths{Data: t.TempDir(), Cache: t.TempDir(), Runtime: t.TempDir()}
	d := New(zerolog.Nop(), paths)
	ch, cancel := d.Subscribe()
	defer cancel()

	dropped := &events.ListenTemporaryError{Error: errors.New("connection reset by peer")}
	d.handleEvent(dropped)
	d.handleEvent(dropped)
	want := wire.Status{
		State:   wire.StateDisconnected,
		PhoneOK: true,
		Error:   "connection interrupted",
	}
	if got := d.Status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
	if n := len(statusEvents(ch)); n != 1 {
		t.Errorf("published %d status events for the repeated drop, want 1", n)
	}

	d.handleEvent(&events.ListenRecovered{})
	want = wire.Status{State: wire.StateConnected, PhoneOK: true}
	if got := d.Status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
	if n := len(statusEvents(ch)); n != 1 {
		t.Errorf("published %d status events for the recovery, want 1", n)
	}
}

// The long poll reports a rejection as an events.HTTPError, whose text is
// only "http 401 while polling". libgm treats 403 the same way, while a 5xx
// is a temporary error it retries on its own.
func TestIsAuthErrorRecognisesLongPollRejection(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		err := events.HTTPError{Action: "polling", Resp: &http.Response{StatusCode: code}}
		if !isAuthError(err) {
			t.Errorf("%v should be recognised as an auth error", err)
		}
	}
	serverError := events.HTTPError{Action: "polling", Resp: &http.Response{StatusCode: http.StatusInternalServerError}}
	if isAuthError(serverError) {
		t.Errorf("%v must not be mistaken for an auth error", serverError)
	}
}
