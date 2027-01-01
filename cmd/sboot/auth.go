// sboot login / logout / whoami — first-party device connect (ux-plan §11.f).
//
// The flow is the Stripe/gh pairing shape over OUR platform, not GitHub's device
// flow: `sboot login` asks the platform to mint a pairing code, prints the code
// and the approve URL, the already-signed-in browser approves the machine, and
// the CLI polls until a token arrives. The token lands in
// <state-dir>/credentials.json, mode 0600, next to state.json.
//
// The wire contract (platform: /api/v1/device — see its route.ts for the
// server half; the field names are /api/v1-append-only and live forever):
//
//	POST /api/v1/device {"host": "<hostname>"}
//	  → 200 {"code", "connect_url", "poll", "interval_secs", "expires_in_secs"}
//	    `poll` is a RELATIVE path carrying a per-pairing secret — the CLI polls
//	    exactly what it is handed and never constructs the URL itself
//	  → 404/405 from a platform released before this flow: fall back to the
//	    copied-token path on /account, by name.
//	GET <api><poll>
//	  → 202 {"pending": true}    approved by nobody yet — poll again
//	  → 200 {"token", "handle"}  approved — store and stop
//	  → 410                      expired, denied, or already collected — stop
//	  → 429                      polling too fast — just wait out the interval
//
// TOKEN RESOLUTION ORDER, used by every authed request (main.go authedRequest):
// SBOOT_TOKEN env → the credentials file, if its `site` matches the platform this
// run is talking to (mismatch warns and is NOT used — a token minted by one
// deployment is noise on another) → the local dev default. The env override is
// deliberate and permanent: CI and the copied-token fallback both live there.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const credentialsFile = "credentials.json"

// credentials is the stored login: the token, which platform issued it, and the
// handle it belonged to when stored (display nicety — `whoami` always re-asks).
type credentials struct {
	Token  string `json:"token"`
	Site   string `json:"site"`
	Handle string `json:"handle,omitempty"`
}

func credentialsPath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, credentialsFile), nil
}

func loadCredentials() *credentials {
	p, err := credentialsPath()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var c credentials
	if json.Unmarshal(b, &c) != nil || c.Token == "" {
		return nil
	}
	return &c
}

func saveCredentials(c *credentials) error {
	p, err := credentialsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ── a sign-in that ended (P178 (5); G5343, G5344) ────────────────────────────────────
//
// When the platform says that a sign-in that worked on this computer has ended, or after `sboot
// logout`, the course files sboot downloaded go (cache.go clearSignedOut) and her projects stay.
//
// NO KEY, NO DELETION (B219; permanent once released). Only the platform's own 401 (its version
// header, a JSON `error`) that carries `"sign_in_ended": true` says so: this sign-in was real and has
// been ended, and will not work again. Any other 401 means only "not now": the door may be shut, or an
// older build may be answering, so she is told to sign in and the labs that are here go on running.
//
// It is the platform's own only from the address sboot asked: a redirect may drop the token (strayed).
//
// And the token it was said of is THE ONE THE PLATFORM ACCEPTED LAST ON THIS COMPUTER, at this address:
// `signed-in`, beside the login file, holds its mark. It may be the stored login or an SBOOT_TOKEN: some
// machines have only the second. A window with an older token of either kind, or a mistyped one, says
// nothing of the computer: another window is signed in. Two cases the mark alone does not settle:
//   - no mark: a stored login 0.24.0 left. Only the platform's approval writes it, with its site, so it counts.
//   - an SBOOT_TOKEN ended, and another login is stored: no command asks about that one while the
//     variable is set, so sboot asks once, with it (askStored, G5451). Ended too: the files go, for the
//     token the mark names. Good: the mark alone changes, SBOOT_TOKEN stays in use. No word: the next asks again.

// signInFile holds the mark of the last token the platform accepted on this computer, or signedOut.
const signInFile = "signed-in"

// endedFirst, before a mark: that token has ended, and there was no word yet on the stored login beside it.
const endedFirst = "ended "

// endedMark is the mark of the token it said that of.
var endedMark string

// signedOut: `sboot logout` ran, and the course files have still to go.
const signedOut = "out"

// signInEnded: the platform told this process that a sign-in of this computer has ended. No bare 401 sets it.
var signInEnded bool

// writesNoState is `sboot run` (run.go).
var writesNoState bool

func readSignIn() string {
	dir, err := stateDir()
	if err != nil {
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(dir, signInFile))
	return strings.TrimSpace(string(b))
}

func writeSignIn(mark string) {
	dir, err := stateDir()
	if err != nil || writesNoState || readSignIn() == mark {
		return
	}
	p := filepath.Join(dir, signInFile)
	err = os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.WriteFile(p+".tmp", []byte(mark+"\n"), 0o600)
	}
	if err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err != nil {
		debugf("could not note the sign-in: %v", err)
	}
}

// tokenMark stands for a token on one platform; the token cannot be had from it.
func tokenMark(token string) string { return sha256hex([]byte(apiURL() + "\n" + token)) }

// noteSignIn: the platform answered this token as an account's.
func noteSignIn() {
	if token, source := resolveToken(); source != "dev" && !strayed {
		writeSignIn(tokenMark(token))
	}
}

// refusedSignIn reports whether a 401 says that a sign-in of this computer ended. It leaves the body readable.
func refusedSignIn(req *http.Request, resp *http.Response) bool {
	if !saysEnded(req, resp) {
		return false
	}
	token, source := resolveToken()
	if req.Header.Get("Authorization") != "Bearer "+token || source == "dev" {
		return false
	}
	endedMark = tokenMark(token)
	last, c := readSignIn(), loadCredentials()
	if source == "login" {
		unmarked := last == "" || last == signedOut || strings.HasPrefix(last, endedFirst)
		return last == endedMark || unmarked && c != nil && c.Site != ""
	}
	if last != endedMark && last != endedFirst+endedMark {
		return false
	}
	if c == nil || c.Token == token || c.Site != "" && strings.TrimRight(c.Site, "/") != apiURL() {
		return true
	}
	ended, good := askStored(c.Token)
	if ended || readSignIn() != last { // clearSignedOut looks again whether she signed in meanwhile
		return ended
	}
	if good {
		writeSignIn(tokenMark(c.Token))
	} else {
		writeSignIn(endedFirst + endedMark)
	}
	return false
}

// saysEnded: this is the platform's own 401, from the address asked, and it carries the key.
func saysEnded(req *http.Request, resp *http.Response) bool {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	var said map[string]any // a struct would take the key in any case of letters
	if err != nil || strayed || resp.StatusCode != http.StatusUnauthorized ||
		json.Unmarshal(body, &said) != nil || said["sign_in_ended"] != true {
		return false
	}
	words, _ := said["error"].(string)
	return words != "" && resp.Header.Get(hdrCLILatest) != "" && !strings.HasPrefix(req.URL.Path, "/api/v1/device")
}

// storedAsked: askStored has asked in this process.
var storedAsked bool

// askStored asks the platform, once in a process and within lockTimeout, about the stored login that
// SBOOT_TOKEN hides: whether that sign-in ended, or is good. Neither when no clear answer came.
func askStored(token string) (ended, good bool) {
	if storedAsked {
		return false, false
	}
	storedAsked = true
	req, err := authedRequest("GET", apiURL()+"/api/v1/completions?limit=1", nil)
	if err != nil {
		return false, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	defer func(was bool) { platformAnswered = was }(platformAnswered) // that was not said to this command's token
	resp, err := send(&http.Client{Timeout: lockTimeout}, req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if saysEnded(req, resp) {
		return true, false
	}
	var r struct {
		User string `json:"user"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	return false, resp.StatusCode == http.StatusOK && r.User != "" && !strayed
}

// signedInSince: another window signed this computer in after the platform's word, and before the files go.
func signedInSince() bool {
	last := readSignIn()
	return last != "" && last != signedOut && last != endedMark && !strings.HasPrefix(last, endedFirst)
}

// siteMismatchNoted keeps the warning to once per run (this binary has no
// goroutines; a bool is the whole synchronisation story).
var siteMismatchNoted bool

// resolveToken is THE token rule. It returns the token and where it came from
// ("env" | "login" | "dev"), so callers can name the source in messages.
func resolveToken() (token, source string) {
	if t := os.Getenv("SBOOT_TOKEN"); t != "" {
		return t, "env"
	}
	if c := loadCredentials(); c != nil {
		if c.Site == "" || strings.TrimRight(c.Site, "/") == apiURL() {
			return c.Token, "login"
		}
		if !siteMismatchNoted {
			siteMismatchNoted = true
			fmt.Fprintf(os.Stderr, "sboot: your stored login is for %s, not %s — not using it.\n",
				c.Site, apiURL())
			fmt.Fprintf(os.Stderr, "sboot: run `sboot login` against this platform, or set %s.\n", tokenAdvice())
		}
	}
	return "sboot-dev-token", "dev"
}

// refusedVariable, asked beside a 401: the token the platform refused is SBOOT_TOKEN's. While that is
// set `sboot login` pairs nothing, so freshTokenWay is the way on, not `sboot login` alone (G6993).
func refusedVariable() bool {
	_, source := resolveToken()
	return source == "env"
}

// freshTokenWay is the product manager's sentence for it, as it stands after a prefix; "P" + freshTokenWay()[1:]
// opens a line of its own.
func freshTokenWay() string {
	return fmt.Sprintf("paste a fresh token from %s/account into SBOOT_TOKEN, or %s and run `sboot login`.", siteURL(), tokenUnsetLine())
}

// sayTokenWay is the way on under a refused token; first is how the caller opens it for a stored login.
func sayTokenWay(first string) {
	if refusedVariable() {
		fmt.Fprintf(os.Stderr, "sboot: %s\n", freshTokenWay())
		return
	}
	fmt.Fprintf(os.Stderr, "sboot: %s with `sboot login`, or paste a fresh token from\n", first)
	fmt.Fprintf(os.Stderr, "sboot:   %s/account   into SBOOT_TOKEN.\n", siteURL())
}

// nobodyToTell: no sign-in, and the platform is ours. The placeholder token is no account
// there, so what is recorded to an account (a run's result, a hint shown) has nowhere to go and is not
// sent. The address matters: a local platform may know the placeholder as an account (development and
// our own tests), so it is asked.
func nobodyToTell() bool {
	_, source := resolveToken()
	return source == "dev" && ourPlatform(apiURL())
}

// ourPlatform is the one place that decides whether an address is the default platform, by its host:
// any capitals, `www.` or not, a path, the scheme's own port, and http for https, which only a mistake
// asks for and which would carry a run unencrypted (G6920); one dot after the name, and that port left
// empty or written with zeros (G6942). It decides nothing else: where a request
// goes is apiURL's word, and which address a stored login is for is resolveToken's.
func ourPlatform(api string) bool {
	h := platformHost(api)
	return h != "" && h == platformHost(defaultAPI)
}

// platformHost is the address's host name, and its port unless that is the scheme's own; "" with no host.
func platformHost(api string) string {
	u, err := url.Parse(api)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), "www.")
	port := strings.TrimLeft(u.Port(), "0")
	if u.Port() == "" || port == map[string]string{"https": "443", "http": "80"}[u.Scheme] {
		return host
	}
	return host + ":" + port
}

// ── login ───────────────────────────────────────────────────────────────────────

// devicePostResp is the minted pairing code. Append-only, like every /api/v1
// shape. `Poll` is the server-issued poll path (it carries the pairing's
// secret); the CLI follows it verbatim rather than knowing the route.
type devicePostResp struct {
	Code       string `json:"code"`
	ConnectURL string `json:"connect_url"`
	Poll       string `json:"poll"`
	Interval   int    `json:"interval_secs"`
	ExpiresIn  int    `json:"expires_in_secs"`
	Err        string `json:"error"`
}

type devicePollResp struct {
	Token  string `json:"token"`
	Handle string `json:"handle"`
	Err    string `json:"error"`
}

func runLogin() int {
	out := os.Stderr // the flow is conversation, not data — stderr end to end
	if offline() {
		fmt.Fprintln(out, "sboot: SBOOT_OFFLINE is set — connecting needs the network. Unset it and retry.")
		return 2
	}
	// SBOOT_TOKEN set: NO device flow (D-WIN-7, sboot-v0.15.0). The env var
	// overrides whatever a pairing would store, so a browser round-trip here
	// would mint a credential this shell can never use. Check the token that IS
	// in force instead and say what it resolves to — the headless learner who
	// pasted a token and then ran `sboot login` "to connect" is done, and the one
	// whose token is stale is told to change the variable, not to approve a code.
	if os.Getenv("SBOOT_TOKEN") != "" {
		fmt.Fprintln(out, "sboot: SBOOT_TOKEN is set, and it overrides any stored login — checking that token instead of pairing a browser.")
		handle, rejected, code := verifyToken(out)
		if code != 0 {
			// Only a REJECTED token earns "change the variable": a network failure
			// or a 5xx judged nothing, and telling that learner to throw a good
			// token away is the skeptic's finding on this branch (2026-09-23).
			if rejected {
				fmt.Fprintf(out, "sboot: paste a fresh token from %s/account into SBOOT_TOKEN, or %s to pair through the browser instead.\n", siteURL(), tokenUnsetLine())
			} else {
				fmt.Fprintln(out, "sboot: the token was not judged — retry when the platform is reachable.")
			}
			return code
		}
		fmt.Fprintf(out, "\n✓ connected as @%s via SBOOT_TOKEN — nothing to store; %s (and take it out of your shell profile if you put it there) if you want `sboot login` to pair this machine instead.\n", handle, tokenUnsetLine())
		return 0
	}

	host, _ := os.Hostname()
	if host == "" {
		host = "this machine"
	}
	body, _ := json.Marshal(map[string]string{"host": host})
	req, err := authedRequest("POST", apiURL()+"/api/v1/device", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(out, "sboot: %v\n", err)
		return 2
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := send(&http.Client{Timeout: 15 * time.Second}, req)
	if err != nil {
		fmt.Fprintf(out, "sboot: could not reach the platform (%v)\n", err)
		fmt.Fprintf(out, "sboot: connect once online, or paste a token from %s/account into SBOOT_TOKEN.\n", siteURL())
		return 2
	}
	var minted devicePostResp
	decodeErr := json.NewDecoder(resp.Body).Decode(&minted)
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		// A platform released before device connect existed. The copied-token path
		// is the documented fallback (ux-plan §11.f), so hand it over by name.
		fmt.Fprintf(out, "sboot: this platform does not support `sboot login` yet.\n")
		fmt.Fprintf(out, "sboot: get a token at %s/account and set it:  %s\n", siteURL(), tokenSetLine("<the token>"))
		return 2
	}
	if decodeErr != nil || minted.Code == "" || minted.ConnectURL == "" || minted.Poll == "" {
		if minted.Err != "" {
			fmt.Fprintf(out, "sboot: the platform refused to mint a pairing code: %s (HTTP %d)\n", minted.Err, resp.StatusCode)
		} else {
			fmt.Fprintf(out, "sboot: unexpected response minting a pairing code (HTTP %d)\n", resp.StatusCode)
		}
		fmt.Fprintf(out, "sboot: fallback: get a token at %s/account and set it:  %s\n", siteURL(), tokenSetLine("<the token>"))
		return 2
	}

	fmt.Fprintf(out, "connect this machine to your %s account\n\n", brandName)
	fmt.Fprintf(out, "  code    %s\n\n", minted.Code)
	fmt.Fprintf(out, "  open    %s\n", minted.ConnectURL)
	fmt.Fprintf(out, "          # already signed in there? one click approves this machine\n")
	// The fallback, ON THE HAPPY PATH (D-WIN-7, 2026-09-13): a machine with no
	// browser to open sat at "waiting for approval" with the token route named
	// only on the error paths. Two facts the screen owes that learner: the link
	// works from any signed-in device, and a pasted token needs no browser here.
	fmt.Fprintf(out, "          # no browser on this machine? open that link on any device — or skip the\n")
	fmt.Fprintf(out, "          # pairing: copy a token from %s/account and run  %s\n\n", siteURL(), tokenSetLine("<the token>"))
	tryOpen(minted.ConnectURL)

	interval := time.Duration(minted.Interval) * time.Second
	if interval < time.Second {
		interval = 3 * time.Second
	}
	deadline := time.Now().Add(10 * time.Minute)
	if minted.ExpiresIn > 0 {
		deadline = time.Now().Add(time.Duration(minted.ExpiresIn) * time.Second)
	}
	pollURL := minted.Poll
	if strings.HasPrefix(pollURL, "/") {
		pollURL = apiURL() + pollURL
	}

	stop := startSpinner(out, "  waiting for approval ")
	granted, code := pollDevice(pollURL, interval, deadline)
	stop()
	if code != 0 {
		return code
	}

	handle := granted.Handle
	if err := saveCredentials(&credentials{Token: granted.Token, Site: apiURL(), Handle: handle}); err != nil {
		// The approval happened; losing the file must not eat the token.
		fmt.Fprintf(out, "sboot: connected, but the token could not be stored (%v).\n", err)
		fmt.Fprintf(out, "sboot: use it directly:  %s\n", tokenSetLine(granted.Token))
		return 1
	}
	noteSignIn()
	p, _ := credentialsPath()
	if handle != "" {
		fmt.Fprintf(out, "\n✓ connected as @%s\n", handle)
	} else {
		fmt.Fprintf(out, "\n✓ connected\n")
	}
	fmt.Fprintf(out, "  token stored in %s (0600) — SBOOT_TOKEN env still overrides.\n\n", p)
	fmt.Fprintf(out, "next:  sboot courses              # pick a course, then `sboot start <id>`\n")
	return 0
}

// pollDevice waits for the browser's approval. Transient trouble (network blips,
// 5xx) is retried; only the platform's explicit answers stop the loop.
func pollDevice(url string, interval time.Duration, deadline time.Time) (devicePollResp, int) {
	out := os.Stderr
	misses := 0
	for {
		if time.Now().After(deadline) {
			fmt.Fprintln(out, "\nsboot: the code expired before it was approved — run `sboot login` again.")
			return devicePollResp{}, 1
		}
		req, err := authedRequest("GET", url, nil)
		if err != nil {
			fmt.Fprintf(out, "\nsboot: %v\n", err)
			return devicePollResp{}, 2
		}
		resp, err := send(&http.Client{Timeout: 15 * time.Second}, req)
		if err != nil {
			time.Sleep(interval)
			continue
		}
		var r devicePollResp
		_ = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusGone:
			fmt.Fprintln(out, "\nsboot: the code expired or the request was denied — nothing was connected.")
			fmt.Fprintln(out, "sboot: run `sboot login` again for a fresh code.")
			return devicePollResp{}, 1
		case resp.StatusCode == http.StatusOK && r.Token != "":
			return r, 0
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted:
			misses = 0
		case resp.StatusCode == http.StatusNotFound:
			// Either "unknown code" or a route that vanished mid-poll. A few in a row
			// means nobody will ever approve this.
			if misses++; misses >= 5 {
				fmt.Fprintln(out, "\nsboot: the platform no longer recognises this pairing code — run `sboot login` again.")
				return devicePollResp{}, 1
			}
		}
		time.Sleep(interval)
	}
}

// ── logout / whoami ─────────────────────────────────────────────────────────────

func runLogout() int {
	p, err := credentialsPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	_, statErr := os.Stat(p)
	if statErr != nil {
		fmt.Fprintln(os.Stderr, "nothing to log out — no stored login on this machine.")
	} else if err := os.Remove(p); err != nil {
		fmt.Fprintf(os.Stderr, "sboot: could not remove %s: %v\n", p, err)
		return 1
	} else {
		fmt.Fprintf(os.Stderr, "logged out — removed %s.\n", p)
	}
	if statErr == nil || readSignIn() != "" { // with neither, nobody was signed in here
		writeSignIn(signedOut) // acted on once SBOOT_TOKEN is gone too
	}
	if os.Getenv("SBOOT_TOKEN") != "" {
		fmt.Fprintf(os.Stderr, "note: SBOOT_TOKEN is still set in your environment and still works — %s too if you meant to disconnect.\n", tokenUnsetLine())
	}
	return 0
}

// runWhoami answers with what the CURRENT credential resolves to — a cheap authed
// call, not a read of the file, because the file is not who you are to the
// platform (SBOOT_TOKEN may override it, the token may be revoked).
func runWhoami() int {
	_, source := resolveToken()
	if offline() {
		fmt.Fprintln(os.Stderr, "sboot: SBOOT_OFFLINE is set — whoami asks the platform, so it cannot answer offline.")
		return 1
	}
	req, err := authedRequest("GET", apiURL()+"/api/v1/completions?limit=1", nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	resp, err := send(&http.Client{Timeout: 10 * time.Second}, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: could not reach the platform (%v)\n", err)
		return 1
	}
	defer resp.Body.Close()
	var r struct {
		User string `json:"user"`
		Err  string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	if resp.StatusCode == http.StatusUnauthorized {
		if source == "dev" {
			// No credential anywhere (D-LINUX-6, 2026-09-13): the old line blamed
			// "your token (the dev default)" — a token the learner never gave, and
			// a name that means nothing outside this repo. Nothing was rejected;
			// nothing was ever presented.
			fmt.Fprintln(os.Stderr, "sboot: not connected yet — run `sboot login`.")
			fmt.Fprintf(os.Stderr, "sboot: no browser here? paste a token from %s/account:  %s\n", siteURL(), tokenSetLine("<the token>"))
			return 1
		}
		fmt.Fprintf(os.Stderr, "sboot: not connected — the platform did not accept your token (%s).\n", tokenSourceNoun(source))
		if source == "env" {
			// `sboot login` cannot pair while the env var is set (it overrides the
			// pairing's credential), so name the two things that CAN work.
			fmt.Fprintf(os.Stderr, "sboot: %s\n", freshTokenWay())
		} else {
			fmt.Fprintf(os.Stderr, "sboot: reconnect with `sboot login`, or paste a fresh token from %s/account into SBOOT_TOKEN.\n", siteURL())
		}
		return 1
	}
	if resp.StatusCode != http.StatusOK || r.User == "" {
		if r.Err == "" {
			r.Err = "unexpected response"
		}
		fmt.Fprintf(os.Stderr, "sboot: %s (HTTP %d)\n", r.Err, resp.StatusCode)
		return 1
	}
	noteSignIn()
	fmt.Printf("@%s\n", r.User)
	fmt.Fprintf(os.Stderr, "  %s · token: %s\n", apiURL(), tokenSourceNoun(source))
	return 0
}

func tokenSourceNoun(source string) string {
	switch source {
	case "env":
		return "SBOOT_TOKEN"
	case "login":
		return "stored login (sboot login)"
	default:
		// Only ever printed on a SUCCESSFUL call — a platform that accepted the
		// built-in development token is a dev server, and the noun says so
		// without the "dev default" phrase a learner once read on a 401.
		return "none stored (this platform accepted the built-in development token)"
	}
}

// verifyToken asks the platform who the CURRENT credential is — runWhoami's
// call, shared with the SBOOT_TOKEN branch of runLogin. Returns the handle and 0,
// or "" and the exit code after printing why; `rejected` is true only when the
// platform ANSWERED 401 — an unreachable platform or a 5xx judged nothing.
func verifyToken(out *os.File) (handle string, rejected bool, code int) {
	req, err := authedRequest("GET", apiURL()+"/api/v1/completions?limit=1", nil)
	if err != nil {
		fmt.Fprintf(out, "sboot: %v\n", err)
		return "", false, 2
	}
	resp, err := send(&http.Client{Timeout: 10 * time.Second}, req)
	if err != nil {
		fmt.Fprintf(out, "sboot: could not reach the platform (%v)\n", err)
		return "", false, 1
	}
	defer resp.Body.Close()
	var r struct {
		User string `json:"user"`
		Err  string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	if resp.StatusCode == http.StatusUnauthorized {
		fmt.Fprintln(out, "sboot: the platform did not accept the token in SBOOT_TOKEN.")
		return "", true, 1
	}
	if resp.StatusCode != http.StatusOK || r.User == "" {
		if r.Err == "" {
			r.Err = "unexpected response"
		}
		fmt.Fprintf(out, "sboot: %s (HTTP %d)\n", r.Err, resp.StatusCode)
		return "", false, 1
	}
	noteSignIn()
	return r.User, false, 0
}

// ── small shared machinery ──────────────────────────────────────────────────────

// startSpinner animates on a TTY and prints the line once anywhere else (CI, a
// pipe). The returned stop erases the spinner glyph so the next line starts
// clean. >2s feedback is §12.2 rule 5; the login poll is the one CLI-owned wait
// this release adds.
func startSpinner(f *os.File, label string) (stop func()) {
	if !isTerminal(f) {
		fmt.Fprintln(f, label+"…")
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		i := 0
		for {
			select {
			case <-done:
				fmt.Fprintf(f, "\r%s… done\n", label)
				close(finished)
				return
			default:
				fmt.Fprintf(f, "\r%s… %c", label, frames[i%len(frames)])
				i++
				time.Sleep(120 * time.Millisecond)
			}
		}
	}()
	return func() { close(done); <-finished }
}

// tryOpen hands a URL to the OS browser, best-effort and only when a human is
// plausibly present (a TTY): a CI job must never spawn a browser. Errors are
// silent — the URL was already printed, which is the part that must work. Never under
// SBOOT_OFFLINE: a page is the network too (G5187).
func tryOpen(url string) {
	if offline() || !isTerminal(os.Stderr) && !isTerminal(os.Stdout) {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}
