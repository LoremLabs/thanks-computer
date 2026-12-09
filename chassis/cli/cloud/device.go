package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

// Device sign-in (the OAuth 2.0 Device Authorization Grant, RFC 8628) is how
// `txco login` works where no browser can open: a server, a container, an SSH
// session. The loopback redirect needs the browser on THIS machine; the device
// flow doesn't. The CLI asks the cloud for a code, shows it with an address to
// open in a browser anywhere, and polls the cloud's token endpoint until the
// person has entered the code and signed in. As with the loopback flow, the
// CLI talks only to the cloud, which adds the identity-provider specifics.

// deviceGrantType is the grant_type a device code is redeemed with.
const deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// defaultPollInterval is how long to wait between polls when the cloud names
// no interval (RFC 8628 §3.2).
const defaultPollInterval = 5 * time.Second

// maxPollFailures is how many polls in a row may fail to get an answer (the
// network, a 5xx) before the sign-in gives up. A few minutes of waiting on a
// person shouldn't be lost to one dropped request.
const maxPollFailures = 5

// deviceAuth is the device authorization endpoint's answer.
type deviceAuth struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
}

// errNoDeviceFlow means the cloud advertises no device authorization endpoint.
var errNoDeviceFlow = errors.New("this cloud doesn't offer sign-in with a code")

// noLocalBrowser reports whether a browser opened from here would be one the
// person can't see or that can't open at all: an SSH session (on macOS `open`
// happily succeeds on the remote machine's screen), or Linux with no display.
// WSL is left to try: it opens the Windows browser with no display set.
func noLocalBrowser() bool {
	for _, k := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	if runtime.GOOS == "linux" && os.Getenv("WSL_DISTRO_NAME") == "" &&
		os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return true
	}
	return false
}

// startDeviceAuth asks the cloud for a device code and the user code that
// goes with it. The request carries nothing: the cloud adds the client_id and
// scope before forwarding upstream.
func startDeviceAuth(ctx context.Context, hc *http.Client, cfg *oidcConfig) (*deviceAuth, error) {
	if cfg.DeviceAuthorizationEndpoint == "" {
		return nil, errNoDeviceFlow
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.DeviceAuthorizationEndpoint, strings.NewReader(""))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, endpointError("device authorization endpoint", resp.Status, body)
	}
	var da deviceAuth
	if err := json.Unmarshal(body, &da); err != nil {
		return nil, fmt.Errorf("decode device authorization response: %w", err)
	}
	if da.DeviceCode == "" || da.UserCode == "" || da.VerificationURI == "" {
		return nil, fmt.Errorf("device authorization response is missing the code or the address to enter it at")
	}
	return &da, nil
}

// sleepFunc waits for d or until ctx ends, whichever is first.
type sleepFunc func(ctx context.Context, d time.Duration) error

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pollDeviceToken polls the cloud's token endpoint with the device code until
// the person has signed in (tokens), refused, or run out of time. It waits the
// interval the cloud asked for between polls, and longer each time the cloud
// says slow_down.
func pollDeviceToken(ctx context.Context, hc *http.Client, cfg *oidcConfig, da *deviceAuth, sleep sleepFunc) (*tokenResponse, error) {
	interval := defaultPollInterval
	if da.Interval > 0 {
		interval = time.Duration(da.Interval) * time.Second
	}
	form := url.Values{}
	form.Set("grant_type", deviceGrantType)
	form.Set("device_code", da.DeviceCode)

	failures := 0
	for {
		if err := sleep(ctx, interval); err != nil {
			return nil, err
		}
		tr, err := postToken(ctx, hc, cfg, form)
		if err == nil {
			return tr, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var oe *oauthError
		if errors.As(err, &oe) {
			switch oe.Code {
			case "authorization_pending":
				failures = 0
				continue
			case "slow_down":
				failures = 0
				interval += 5 * time.Second
				continue
			case "access_denied":
				return nil, errors.New("the sign-in was cancelled in the browser")
			case "expired_token":
				return nil, errors.New("the code expired before the sign-in finished — run `txco login` again for a new one")
			case "server_error", "temporarily_unavailable":
				// fall through to the retry count below
			default:
				return nil, err
			}
		}
		// No verdict on the code: the network, the cloud or its upstream
		// hiccuped. The person may be mid-sign-in, so try again a few times.
		failures++
		if failures >= maxPollFailures {
			return nil, err
		}
	}
}

// deviceSignIn runs the whole device flow: get a code, show it, wait for the
// sign-in. It returns the tokens and when they were obtained.
func deviceSignIn(ctx context.Context, hc *http.Client, cfg *oidcConfig, stdout io.Writer) (*tokenResponse, time.Time, error) {
	da, err := startDeviceAuth(ctx, hc, cfg)
	if err != nil {
		if errors.Is(err, errNoDeviceFlow) {
			return nil, time.Time{}, err
		}
		return nil, time.Time{}, fmt.Errorf("couldn't get a sign-in code: %w", err)
	}
	// The code can't outlive its expiry, whatever --timeout says.
	if da.ExpiresIn > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(da.ExpiresIn)*time.Second)
		defer cancel()
	}
	printDevicePrompt(stdout, da)

	tr, err := pollDeviceToken(ctx, hc, cfg, da, sleepCtx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, time.Time{}, errors.New("timed out waiting for the sign-in — run `txco login` again for a new code")
		}
		return nil, time.Time{}, err
	}
	return tr, time.Now(), nil
}

// printDevicePrompt shows where to sign in and the code to enter there. The
// first address carries the code, for a terminal whose links can be clicked;
// the short one is for typing into a phone.
func printDevicePrompt(w io.Writer, da *deviceAuth) {
	open := da.VerificationURIComplete
	if open == "" {
		open = da.VerificationURI
	}
	fmt.Fprintf(w, "Sign in from a browser on any device. Open:\n\n  %s\n\n", open)
	if open != da.VerificationURI {
		fmt.Fprintf(w, "and check that it shows this code:\n\n  %s\n\n", da.UserCode)
		fmt.Fprintf(w, "Typing it in? Go to %s and enter the code there.\n", da.VerificationURI)
	} else {
		fmt.Fprintf(w, "and enter this code:\n\n  %s\n\n", da.UserCode)
	}
	if da.ExpiresIn >= 60 {
		fmt.Fprintf(w, "The code is good for %d minutes. ", da.ExpiresIn/60)
	}
	fmt.Fprintf(w, "Waiting for you to sign in...\n\n")
}
