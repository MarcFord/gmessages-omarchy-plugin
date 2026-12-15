package daemon

import (
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"

	"github.com/MarcFord/gmessages-omarchy-plugin/internal/browser"
	"github.com/MarcFord/gmessages-omarchy-plugin/internal/wire"
)

// Google rotates session cookies (notably __Secure-1PSIDTS) as the user
// browses, so the copy captured at pairing time goes stale on its own. Every
// authenticated call then fails with HTTP 401 and the UI fills with
// "invalid authentication credentials".
//
// Rather than make the user re-pair, re-read the cookies from the browser
// profile and retry once. The browser is already keeping them fresh.
//
// That is the only repair the daemon attempts on its own. When it is not
// enough the daemon reports an error and waits. It must never start a
// pairing by itself: pairing makes the phone ask the user to confirm, so an
// unprompted attempt looks like a spurious notification, and a retry loop
// of them spams the phone. Pairing is only ever started by an explicit
// request — "Try again" in the panel, or `gmessagesd pair`.

// cookieRefreshInterval throttles re-reads so a burst of failing calls cannot
// hammer the cookie database.
const cookieRefreshInterval = 30 * time.Second

type cookieRefresher struct {
	mu   sync.Mutex
	last time.Time
}

// isSessionInvalid marks the failure Google returns once it has torn down the
// web session entirely. Fresh cookies do not fix this: the auth token is bound
// to the dead session, so the only way back is to pair again.
// changedCookies names the cookies whose values differ. Names only: the values
// are live credentials and must never reach a log.
func changedCookies(auth *libgm.AuthData, fresh map[string]string) []string {
	auth.CookiesLock.RLock()
	defer auth.CookiesLock.RUnlock()

	var changed []string
	for name, value := range fresh {
		if auth.Cookies[name] != value {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

func isSessionInvalid(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "SESSION_COOKIE_INVALID")
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// 403 is included because libgm treats a 401 or 403 on the long poll
	// alike as a fatal authentication failure.
	return strings.Contains(msg, "401") ||
		strings.Contains(msg, "403") ||
		strings.Contains(msg, "invalid authentication") ||
		strings.Contains(msg, "unauthenticated") ||
		strings.Contains(msg, "oauth 2 access token")
}

// refreshBrowserCookies re-reads Google cookies from the browser and installs
// them on the live client.
//
// refreshed reports whether the cookies were replaced. attempted reports
// whether the browser was actually read; it is false when the throttle
// declined because another refresh ran moments ago or is still running, which
// leaves the outcome of that one to decide what the failure means. It does
// not touch the connection state: the caller decides what a failure means,
// and SetProfile uses it too, where it must not overwrite the hint the user
// is reading on the pairing screen.
func (d *Daemon) refreshBrowserCookies() (refreshed, attempted bool) {
	d.cookies.mu.Lock()
	if time.Since(d.cookies.last) < cookieRefreshInterval {
		d.cookies.mu.Unlock()
		return false, false
	}
	d.cookies.last = time.Now()
	d.cookies.mu.Unlock()

	for _, p := range d.candidateProfiles() {
		cookies, err := browser.ExtractGoogleCookies(p)
		if err != nil || len(wire.MissingGaiaCookies(cookies)) > 0 {
			continue
		}
		d.mu.RLock()
		auth := d.auth
		d.mu.RUnlock()
		if auth == nil {
			return false, true
		}
		changed := changedCookies(auth, cookies)
		auth.SetCookies(cookies)
		d.saveSession()
		d.log.Info().
			Str("profile", p.Name).
			Strs("updated", changed).
			Msg("Refreshed Google cookies from browser")
		return true, true
	}

	d.log.Warn().Msg("Could not refresh cookies from any browser profile")
	return false, true
}

// setAuthError reports an authentication failure the daemon could not recover
// from. It only ever changes the status: the stored session is kept, because
// the failure does not mean Google has signed the device out (GaiaLoggedOut
// is that, and is handled separately) and discarding it here would lose it
// for nothing. What is needed is a new pairing, and that waits for the user.
func (d *Daemon) setAuthError(err error) {
	d.log.Warn().Err(err).Msg("Authentication failed; waiting for the user to pair again")
	d.setError(
		"Google sign-in expired — pair again",
		"Google no longer accepts this sign-in and the daemon will not pair again on its own. "+
			"Press \"Try again\" and confirm the emoji shown on your phone.")
}

// withAuthRetry runs op and, on an authentication failure, tries the one
// repair that needs nothing from the user: fresh cookies from the browser,
// then a single retry. If that is not enough the failure is reported and the
// caller's error returned as is.
func withAuthRetry[T any](d *Daemon, op func() (T, error)) (T, error) {
	result, err := op()
	if !isAuthError(err) {
		return result, err
	}

	// A dead session cannot be revived with cookies, so do not even read
	// the browser; it needs a new pairing.
	if !isSessionInvalid(err) {
		d.log.Warn().Err(err).Msg("Request failed authentication; refreshing cookies")
		refreshed, attempted := d.refreshBrowserCookies()
		switch {
		case !attempted:
			// Another refresh ran moments ago. It either already reported
			// the failure or is still recovering from it; either way this
			// call must not speak for it.
			return result, err
		case refreshed:
			result, err = op()
			if !isAuthError(err) {
				return result, err
			}
		}
	}

	d.setAuthError(err)
	return result, err
}
