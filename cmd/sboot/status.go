// Bare `sboot` — the orientation screen — plus `sboot courses` and the
// current-lab resolution every stage-optional command leans on (ux-plan §5,
// ratified §11.b/§11.c; the ux-v2 CLI tiles are the copy of record).
//
// The three questions every session starts with — where am I, what's next, how —
// are answered here at zero cost, exit 0, in every state (P1). The data model:
//
//	which labs exist, in order   the spec manifest (cached first, fetch once)
//	which are DONE               the server's completions (GET /api/v1/completions)
//	                             when online — server truth — cached in state.json
//	                             for offline orientation ("as of last sync", P7)
//	what the catalog holds       GET /api/v1/courses, cached the same way
//
// The CURRENT lab is the first live lab the server has not verified. That single
// rule is what lets `sboot test`/`submit`/`hint`/`debug` drop their stage
// argument — and the defaulted stage is ALWAYS printed, so the choice is visible
// and `sboot test <stage>` visibly overrides it.
//
// Both catalog routes are being introduced alongside this CLI. A platform that
// does not serve them yet answers 404, and every consumer here degrades to the
// cache, then to a pointer at the website — never a wall (P7).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// ── the catalog (GET /api/v1/courses) ───────────────────────────────────────────

// catalogCourse is one catalog row (ux-plan §7.1; the field names are the
// /api/v1/courses route's, append-only). `path`/`path_order` are null for the
// no-path stubs, which Go reads as their zero values.
type catalogCourse struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Domain     string `json:"domain"`
	Live       int    `json:"live"`
	Total      int    `json:"total"`
	FreeStages int    `json:"free_stages"`
	Path       string `json:"path"`
	PathOrder  int    `json:"path_order"`
	// "wsl2" or "" — the course's `windows` key (sprint 8 #112; wsl2.go). Absent
	// from every row without the key and from every older platform. Kept in
	// state.json's catalog cache, so `start` can still answer from it when the
	// spec manifest would not.
	Windows string `json:"windows,omitempty"`
}

// fetchCatalog pulls the catalog. It accepts both a `{"courses": [...]}` wrapper
// and a bare array, because the route ships alongside this binary and a released
// CLI cannot be patched to match a shape decided later.
func fetchCatalog() ([]catalogCourse, error) {
	if offline() {
		return nil, errors.New("SBOOT_OFFLINE is set")
	}
	req, err := authedRequest("GET", apiURL()+"/api/v1/courses", nil)
	if err != nil {
		return nil, err
	}
	resp, err := send(&http.Client{Timeout: 10 * time.Second}, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Err string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Err == "" {
			e.Err = "no catalog on this platform"
		}
		return nil, &apiError{status: resp.StatusCode, msg: e.Err}
	}
	var body []byte
	buf := make([]byte, 1024)
	for {
		n, readErr := resp.Body.Read(buf)
		body = append(body, buf[:n]...)
		if readErr != nil {
			break
		}
		if len(body) > 1<<20 {
			return nil, errors.New("catalog response too large")
		}
	}
	var wrapped struct {
		Courses []catalogCourse `json:"courses"`
	}
	if json.Unmarshal(body, &wrapped) == nil && wrapped.Courses != nil {
		return wrapped.Courses, nil
	}
	var bare []catalogCourse
	if json.Unmarshal(body, &bare) == nil && bare != nil {
		return bare, nil
	}
	return nil, errors.New("unreadable catalog response")
}

// catalog returns the freshest catalog it can: the platform's, cached on the way
// through, else the cache, else nothing. `src` is "server" | "cache" | "none".
func catalog(st *guidanceState) (courses []catalogCourse, src string) {
	if cs, err := fetchCatalog(); err == nil && strayed {
		return cs, "server" // shown, and not kept
	} else if err == nil {
		st.setCatalog(&catalogCache{Courses: cs, SyncedAt: time.Now().UTC().Format(time.RFC3339)})
		return cs, "server"
	} else {
		debugf("catalog fetch skipped (%v)", err)
	}
	if st.Catalog != nil && len(st.Catalog.Courses) > 0 {
		return st.Catalog.Courses, "cache"
	}
	return nil, "none"
}

// sortCatalog: live courses first, otherwise the server's own order preserved
// (the route already answers path bands in step order — a stable partition is
// all the CLI adds).
func sortCatalog(cs []catalogCourse) []catalogCourse {
	out := append([]catalogCourse(nil), cs...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Live > 0 && out[j].Live == 0
	})
	return out
}

// ── completions (GET /api/v1/completions) ───────────────────────────────────────

// flexBool reads the platform's booleans whichever way they arrive: SQLite hands
// the driver 0/1, Postgres hands it true/false, and this binary must keep parsing
// both forever.
type flexBool bool

func (b *flexBool) UnmarshalJSON(d []byte) error {
	switch strings.TrimSpace(string(d)) {
	case "true":
		*b = true
	case "false", "null", "0":
		*b = false
	default:
		var n float64
		if err := json.Unmarshal(d, &n); err == nil {
			*b = n != 0
			return nil
		}
		*b = false
	}
	return nil
}

type attemptRow struct {
	CourseID string   `json:"course_id"`
	Course   string   `json:"course"` // tolerated alternate spelling
	StageID  string   `json:"stage_id"`
	Stage    string   `json:"stage"`
	Score    int      `json:"score"`
	MaxScore int      `json:"max_score"`
	Passed   flexBool `json:"passed"`
	Verified flexBool `json:"verified"`
	Created  string   `json:"created_at"`
	// THE GRADE THAT STANDS (2026-10-05, ledger G499 = D-LINUX-17's CLI half). On a
	// verified row, Score/MaxScore are the Complete press's COPY of the passed
	// submission's points, never refreshed, so after a rubric change the dashboard
	// read 10/10 beside a 16/16 submit. A platform from 2026-10-05 adds the newest
	// passed submission's points — the pair the lab page's header shows (G496) — and
	// verifiedScore prefers them. ADDED fields (/api/v1 is append-only): absent from
	// an older platform, and on a row with no passed submission known, which leaves
	// today's reading exactly as it was.
	LatestPassedScore *int `json:"latest_passed_score"`
	LatestPassedMax   *int `json:"latest_passed_max_score"`
}

// verifiedScore is what a verified row prints as its points: the grade that stands
// when the platform sent it, else the row's own copy; "" when there is no maximum.
func (a attemptRow) verifiedScore() string {
	if a.LatestPassedScore != nil && a.LatestPassedMax != nil && *a.LatestPassedMax > 0 {
		return fmt.Sprintf("%d/%d", *a.LatestPassedScore, *a.LatestPassedMax)
	}
	if a.MaxScore > 0 {
		return fmt.Sprintf("%d/%d", a.Score, a.MaxScore)
	}
	return ""
}

func (a attemptRow) course() string {
	if a.CourseID != "" {
		return a.CourseID
	}
	return a.Course
}

func (a attemptRow) stage() string {
	if a.StageID != "" {
		return a.StageID
	}
	return a.Stage
}

type completionsData struct {
	handle   string
	attempts []attemptRow // newest first, as the server orders them
	// The answer's `passed_submissions`, every course's when the fetch was
	// unscoped (filtered per course by syncFromAttempts, as the rows are). nil when
	// the platform sent no such key (one from before #31): unknown, not none.
	passed *[]passedSubmission
	// The labs of the course asked about that the account's plan holds shut: the platform's own
	// answer to "may this account download that lab's tests", for every lab it lists. nil when it
	// sent no such key (an unscoped answer, a course it does not serve this account, a platform
	// from before 2026-11-24): not known.
	locks *[]planLock
}

// planLock is one entry of the answer's `locks` (platform/lib/access.ts courseLocks).
type planLock struct {
	StageID string `json:"stage_id"`
	Lock    string `json:"lock"`   // "plan" or "lapsed" so far (planLock.shuts)
	Reason  string `json:"reason"` // the sentence that lab's 403 carries
}

// completionsAsked: this process has asked for a course's progress, whatever came back.
var completionsAsked = map[string]bool{}

// completionsTimeout bounds that question; before a run, in the clean-up (askLocks) and when a submit
// that passed asks again it is shorter.
var completionsTimeout = 10 * time.Second

// lastAnswer keeps each course's last scoped completions answer of this process (tidyCourse).
var lastAnswer = map[string]*completionsData{}

// passedSubmission is one stage's newest PASSED official grade, as GET
// /api/v1/completions appends it (2026-10-16, sprint 3 #31, ledger G972): the
// row lib/db.ts latestPassedSubmissions answers, the same one G499 reads its
// pair from. ADDED (/api/v1 is append-only): an older platform sends no key.
type passedSubmission struct {
	CourseID string `json:"course_id"`
	StageID  string `json:"stage_id"`
	ID       string `json:"id"`
	Score    int    `json:"score"`
	MaxScore int    `json:"max_score"`
}

// fetchCompletions asks the platform for this account's attempts. `course` may
// be "" for all courses. The ?course=&limit= parameters are understood by the
// platform this ships beside and harmlessly ignored by an older one — the
// response shape is the same either way, and this filters again client-side.
func fetchCompletions(course string) (*completionsData, error) {
	if offline() {
		return nil, errors.New("SBOOT_OFFLINE is set")
	}
	u := apiURL() + "/api/v1/completions?limit=200"
	if course != "" {
		u += "&course=" + course
	}
	req, err := authedRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	completionsAsked[course] = true
	resp, err := send(&http.Client{Timeout: completionsTimeout}, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		User     string              `json:"user"`
		Attempts []attemptRow        `json:"attempts"`
		Passed   *[]passedSubmission `json:"passed_submissions"`
		Locks    *[]planLock         `json:"locks"`
		Err      string              `json:"error"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&r)
	// The status first, the body only for its message (G768): a 401 whose body is
	// not JSON — a protected preview's HTML, a proxy's page — is still the
	// platform's refusal, and cacheLabel reads it off *apiError.
	if resp.StatusCode != http.StatusOK {
		if decodeErr != nil || r.Err == "" {
			r.Err = "unexpected response"
		}
		return nil, &apiError{status: resp.StatusCode, msg: r.Err}
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("HTTP %d: %w", resp.StatusCode, decodeErr)
	}
	if strayed {
		return nil, &apiError{status: resp.StatusCode, msg: "unexpected response"}
	}
	progressAsked = true
	if r.User != "" {
		noteSignIn()
	}
	d := &completionsData{handle: r.User, passed: r.Passed, locks: r.Locks}
	for _, a := range r.Attempts {
		if course != "" && a.course() != course {
			continue
		}
		if a.course() == "" || a.stage() == "" {
			continue
		}
		d.attempts = append(d.attempts, a)
	}
	if course != "" {
		lastAnswer[course] = d
		if d.locks != nil {
			delete(planShut, course)
			for _, l := range *d.locks {
				heardLock(course, l)
			}
		}
	}
	return d, nil
}

// syncFromAttempts folds an attempt list into one course's cacheable progress.
func syncFromAttempts(d *completionsData, course string) *courseSync {
	cs := &courseSync{
		Verified: map[string]string{},
		Practice: map[string]string{},
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
	}
	for _, a := range d.attempts {
		if a.course() != course {
			continue
		}
		if bool(a.Verified) && bool(a.Passed) {
			if _, have := cs.Verified[a.stage()]; !have {
				cs.Verified[a.stage()] = a.verifiedScore()
			}
		}
	}
	for _, a := range d.attempts { // newest-first: keep each stage's latest practice
		if a.course() != course || bool(a.Verified) {
			continue
		}
		if _, done := cs.Verified[a.stage()]; done {
			continue
		}
		if _, have := cs.Practice[a.stage()]; !have && a.MaxScore > 0 {
			cs.Practice[a.stage()] = fmt.Sprintf("%d/%d", a.Score, a.MaxScore)
		}
		if cs.LastAttempt == "" {
			cs.LastAttempt = a.stage()
		}
	}
	// Submitted, not Completed (G972): a stage with a passed submission and no
	// verified row. Only when the answer said (d.passed non-nil); mergeSync keeps
	// the cached map when it did not.
	if d.passed != nil {
		cs.submittedKnown = true
		for _, p := range *d.passed {
			if p.CourseID != course || p.StageID == "" {
				continue
			}
			if _, done := cs.Verified[p.StageID]; done {
				continue
			}
			if cs.Submitted == nil {
				cs.Submitted = map[string]*submittedGrade{}
			}
			g := &submittedGrade{URL: submissionLink("", course, p.StageID, p.ID)}
			if p.MaxScore > 0 {
				g.Score = fmt.Sprintf("%d/%d", p.Score, p.MaxScore)
			}
			cs.Submitted[p.StageID] = g
		}
	}
	return cs
}

// startedCourses lists course ids by most-recent activity, newest first: every
// course with a practice run or an official grade in the answer. A course whose
// only record is a passed official grade (no attempt row, G1331) comes after the
// ones with attempts, since a passed submission carries no time to order it by.
func startedCourses(d *completionsData) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range d.attempts {
		if c := a.course(); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if d.passed != nil {
		for _, p := range *d.passed {
			if c := p.CourseID; c != "" && p.StageID != "" && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// cacheLabel says WHY a view is served from the progress cache, given the error
// the completions fetch failed with (QA RL19-1, G721/G750). A 401 is the platform
// ANSWERING — online, no login — and on a fresh install's own check line (install.sh
// runs a bare `sboot`) "offline" sent a learner to look at their network. Only a
// fetch nothing answered (or SBOOT_OFFLINE) is offline; any other answer is just
// stale progress.
func cacheLabel(err error) string {
	var ae *apiError
	switch {
	case errors.As(err, &ae) && ae.status == http.StatusUnauthorized:
		return "not signed in — as of last sync"
	case errors.As(err, &ae):
		return "as of last sync"
	}
	return "offline — as of last sync"
}

// courseProgress is the "server truth when online, cache offline" rule for one
// course. src is "server" | "cache" | "none"; fetchErr is why the live answer
// was not had (nil on "server"), so a screen can tell a 401 from no network
// (cacheLabel, G721; repoStatus, G915).
func courseProgress(st *guidanceState, course string) (cs *courseSync, src string, fetchErr error) {
	d, err := fetchCompletions(course)
	if err == nil {
		// mergeSync, not setSync: a lab this account was seen verified stays
		// verified (PL-1, G463) — the window the answer comes from can bury it.
		cs = st.mergeSync(course, syncFromAttempts(d, course), d.handle, len(d.attempts) > 0)
		return cs, "server", nil
	}
	debugf("completions fetch skipped (%v)", err)
	if cached := st.Sync[course]; cached != nil {
		return cached, "cache", err
	}
	return nil, "none", err
}

// cachedHints is the cached spec's hints.json, or nil: no spec cached, no hints
// published, or a file that does not parse. Reads the cache only, like the rest
// of this screen.
func cachedHints(course, stage string) *hintsFile {
	s, ok := cachedSpec(course)
	if !ok {
		return nil
	}
	return loadHintsFile(s.dir, stage)
}

// ── the lab list (the spec manifest) ────────────────────────────────────────────

type labInfo struct {
	Stage string
	Title string
	Live  bool
}

func labsFromManifest(m *specManifest) []labInfo {
	var out []labInfo
	for _, l := range m.Labs {
		out = append(out, labInfo{Stage: l.Stage, Title: l.Title, Live: l.Live})
	}
	return out
}

// manifestMemo keeps a lab list this run FETCHED (as opposed to read off disk),
// so one command never fetches the manifest twice, and a title stays available
// to the grading header even when the spec has not been materialised into the
// cache yet. Fetch results only — disk reads are cheap and staying un-memoized
// keeps them honest when the cache dir changes under a test. Per process, never
// persisted; no goroutines, so a plain map suffices.
var manifestMemo = map[string]struct {
	labs  []labInfo
	title string
}{}

// cachedLabsInfo reads the lab list without touching the network — what the
// explicit-stage paths use for titles, so naming a stage never costs a fetch.
func cachedLabsInfo(course string) ([]labInfo, string) {
	if m, ok := manifestMemo[course]; ok {
		return m.labs, m.title
	}
	s, ok := cachedSpec(course)
	if !ok {
		return nil, ""
	}
	m := s.cachedManifest()
	if m == nil {
		return nil, ""
	}
	return labsFromManifest(m), m.Title
}

func memoManifest(course string, labs []labInfo, title string) {
	manifestMemo[course] = struct {
		labs  []labInfo
		title string
	}{labs, title}
}

// manifestLabs is cachedLabsInfo with a network fallback, for the paths that
// need an answer (status, the stage default) on a machine with nothing cached.
func manifestLabs(course string) ([]labInfo, string, error) {
	if labs, title := cachedLabsInfo(course); labs != nil {
		return labs, title, nil
	}
	m, err := fetchManifest(course)
	if err != nil {
		return nil, "", err
	}
	labs := labsFromManifest(m)
	memoManifest(course, labs, m.Title)
	return labs, m.Title, nil
}

// labListOld holds each course whose lab list could not be asked for again in this process (labsNow).
var labListOld = map[string]bool{}

// labsNow is the lab list once more, when nothing on it is left for her: a lab may have opened since
// the list was stored, and no bare command would ever hear of it (G6999). Asked once in a process, for
// lockTimeout at most, and only when the platform has just answered her progress (src): somebody with
// a lab to do makes no request here. Any answer that is no list leaves the stored one, and is said.
// It reads: what stores a new version is the download that follows, as for any lab (prepareSpec).
func labsNow(course string, labs []labInfo, title string, cs *courseSync, src string) ([]labInfo, string) {
	_, fetched := fetchedManifest[course]
	if src != "server" || strayed || fetched || labListOld[course] || slices.ContainsFunc(labs, func(l labInfo) bool {
		_, done := cs.Verified[l.Stage]
		return l.Live && !done
	}) {
		return labs, title
	}
	defer func(d time.Duration) { manifestTimeout = d }(manifestTimeout)
	manifestTimeout = lockTimeout
	m, err := fetchManifest(course)
	if err != nil || strayed || len(m.Labs) == 0 {
		debugf("the lab list was not had again (%v)", err)
		labListOld[course] = true
		return labs, title
	}
	labs = labsFromManifest(m)
	memoManifest(course, labs, m.Title)
	return labs, m.Title
}

// isWelcomeLab: a `00-*` stage is the course's welcome/setup lab (ux-plan §14)
// — always free, outside the marketed lab count and outside every "N of M"
// numerator. It still occupies its place in the lab ORDER (it is the fresh
// learner's current lab, and completing it is what opens lab 01), so only the
// COUNTS skip it, never the row lists. The platform's catalog live/total are
// marketed (numbered-only) for the same reason, and the mock's status tiles
// show "1 of 2 live labs verified" with `00 welcome ✓ verified` dim above.
func isWelcomeLab(stage string) bool {
	return strings.HasPrefix(stage, "00-")
}

// closedSetup: a setup lab that is not live, and that she has not verified, is nothing to come
// (os-rust's 00, G6998). It is outside every count already; it is never the next lab and has no row.
func closedSetup(l labInfo, verified map[string]string) bool {
	_, done := verified[l.Stage]
	return isWelcomeLab(l.Stage) && !l.Live && !done
}

// labNumber is the leading digits of a stage id ("02-glass-cockpit" → "02").
func labNumber(stage string) string {
	for i, r := range stage {
		if r < '0' || r > '9' {
			return stage[:i]
		}
	}
	return stage
}

// labSlug renders a stage id the way the status rows do: number column + slug
// ("02-glass-cockpit" → "glass-cockpit").
func labSlug(stage string) string {
	n := labNumber(stage)
	return strings.TrimPrefix(strings.TrimPrefix(stage, n), "-")
}

// labTitle is the human title for a stage, "" when the manifest does not carry
// one (the fallback is the stage id itself, applied by the renderers).
func labTitle(course, stage string) string {
	labs, _ := cachedLabsInfo(course)
	for _, l := range labs {
		if l.Stage == stage {
			return l.Title
		}
	}
	return ""
}

// resolveStageArg maps an explicit stage argument onto the manifest's id, by the
// same rule the engine uses (exact id, else the lab number). An unknown arg passes
// through, and the spec fetch refuses it by name (cache.go ensureSpec).
//
// THE NUMBER ALONE IS NOT ONLY A CACHE LOOKUP (G4620, sboot-v0.25.0). The lab list
// is read off this machine's cache first, so naming a lab costs no request; but a
// number the cached list cannot map — nothing downloaded yet, or a lab published
// since the last download — passed through as "04", and the spec fetch then refused
// it ("course … has no lab \"04\"") where the full id downloads the lab and grades.
// Such a number asks the platform's lab list (the same GET the spec fetch makes
// next), and that list is kept for the rest of this run. Offline, or when the
// platform does not answer, it passes through as before.
func resolveStageArg(course, arg string) (string, string) {
	labs, _ := cachedLabsInfo(course)
	if stage, title, ok := matchStageArg(labs, arg); ok {
		return stage, title
	}
	if arg != "" && labNumber(arg) == arg {
		if m, err := fetchManifest(course); err == nil {
			fresh := labsFromManifest(m)
			memoManifest(course, fresh, m.Title)
			if stage, title, ok := matchStageArg(fresh, arg); ok {
				return stage, title
			}
		}
	}
	return arg, ""
}

// matchStageArg is resolveStageArg's rule over one lab list: the exact id, else
// the lab of that number.
func matchStageArg(labs []labInfo, arg string) (string, string, bool) {
	for _, l := range labs {
		if l.Stage == arg {
			return l.Stage, l.Title, true
		}
	}
	if n := labNumber(arg); n != "" {
		for _, l := range labs {
			if strings.TrimLeft(labNumber(l.Stage), "0") == strings.TrimLeft(n, "0") &&
				(arg == n || strings.HasPrefix(l.Stage, n)) {
				return l.Stage, l.Title, true
			}
		}
	}
	return "", "", false
}

// ── the current lab ─────────────────────────────────────────────────────────────

// frontierInfo describes "every live lab is verified": what comes next (possibly
// nothing listed) and the live/listed counts for the message.
type frontierInfo struct {
	next   *labInfo // the first unverified lab, which is not live; nil if none is listed. Not a closedSetup
	live   int
	listed int
}

// currentLab picks the first LIVE lab the server has not verified.
// Returns exactly one of lab (ok) or fr (frontier). err covers "cannot know":
// no lab list reachable, or no progress source at all.
func currentLab(st *guidanceState, course string) (lab labInfo, fr *frontierInfo, src string, err error) {
	labs, title, err := manifestLabs(course)
	if err != nil {
		return labInfo{}, nil, "", fmt.Errorf("cannot fetch the lab list for %s (%v)", course, err)
	}
	cs, src, fetchErr := courseProgress(st, course)
	if cs == nil {
		why := "is unreachable"
		var ae *apiError
		if errors.As(fetchErr, &ae) {
			why = fmt.Sprintf("answered HTTP %d", ae.status)
		}
		return labInfo{}, nil, src, fmt.Errorf("cannot tell which lab is current: no progress is cached and the platform %s", why)
	}
	labs, _ = labsNow(course, labs, title, cs, src)
	live := 0
	for _, l := range labs {
		if l.Live {
			live++
		}
	}
	for _, l := range labs {
		if _, done := cs.Verified[l.Stage]; done {
			continue
		}
		if l.Live {
			return l, nil, src, nil
		}
	}
	f := &frontierInfo{live: live, listed: len(labs)}
	for i, l := range labs {
		if _, done := cs.Verified[l.Stage]; !done && !closedSetup(l, cs.Verified) {
			f.next = &labs[i]
			break
		}
	}
	return labInfo{}, f, src, nil
}

// previousVerifiedLab names the LIVE lab immediately before `stage` in the
// course's lab order, when the learner holds a VERIFIED completion on it — or
// "" otherwise. The other half of the R1-7 signal (state.go hasLocalWork): a
// defaulted submit on an untouched stage whose predecessor just completed is
// the resubmit-after-Complete footgun, and this is the lab the learner
// probably meant.
//
// Reads only what this process already has — the manifest memo/spec cache and
// the state.json sync the defaulting path itself refreshed — so it costs no
// network call and degrades to "" (no special copy) when either is absent.
func previousVerifiedLab(st *guidanceState, course, stage string) string {
	labs, _ := cachedLabsInfo(course)
	cs := st.Sync[course]
	if cs == nil || len(labs) == 0 {
		return ""
	}
	prev := ""
	for _, l := range labs {
		if l.Stage == stage {
			if prev == "" {
				return ""
			}
			if _, done := cs.Verified[prev]; done {
				return prev
			}
			return ""
		}
		if l.Live {
			prev = l.Stage
		}
	}
	return ""
}

// ── bare `sboot` ────────────────────────────────────────────────────────────────

func runStatus(jsonOut bool) int {
	st := loadState()
	r, err := findRepo()
	if err != nil {
		code := outOfRepoStatus(st, jsonOut)
		saveQuietly(st)
		return code
	}
	code := repoStatus(st, r, jsonOut)
	saveQuietly(st)
	return code
}

func saveQuietly(st *guidanceState) {
	if err := st.save(); err != nil {
		debugf("could not save state: %v", err)
	}
}

// repoStatus is the in-repo orientation screen (the S3/S5 tiles).
func repoStatus(st *guidanceState, r repo, jsonOut bool) int {
	labs, title, err := manifestLabs(r.course)
	if err != nil {
		// P7: a workspace with nothing cached and no network still orients. A
		// platform that ANSWERED is not unreachable (QA WK1-C-1, G915 — G721's
		// class): a 401 is a machine with no login, and its next move is the login.
		why := "no lab list cached and the platform is unreachable"
		next := "sboot test                # once you are connected"
		var ae *apiError
		if errors.As(err, &ae) {
			why = "no lab list cached (the platform answered: " + serverMessage(ae.msg) + ")"
			next = "sboot test"
			if ae.status == http.StatusUnauthorized {
				why = "no lab list cached (not signed in)"
				next = "sboot login               # then bare sboot shows your labs"
				if refusedVariable() {
					next = freshTokenWay()
				}
			}
		}
		if jsonOut {
			return statusJSON(map[string]any{
				"command": "status", "in_repo": true, "course": r.course,
				"error": why,
			})
		}
		fmt.Printf("%s — %s.\n\n", r.course, why)
		fmt.Printf("next:  %s\n", next)
		fmt.Printf("read:  %s/courses/%s\n", siteURL(), r.course)
		return 0
	}
	cs, src, progressErr := courseProgress(st, r.course)
	if cs == nil {
		cs = &courseSync{Verified: map[string]string{}}
	}
	labs, title = labsNow(r.course, labs, title, cs, src)

	// Marketed counters — welcome labs are outside every numerator (§14). The
	// row list below still shows them; only the counting skips them.
	live, verifiedLive := 0, 0
	for _, l := range labs {
		if !l.Live || isWelcomeLab(l.Stage) {
			continue
		}
		live++
		if _, done := cs.Verified[l.Stage]; done {
			verifiedLive++
		}
	}
	var current *labInfo
	for i, l := range labs {
		if _, done := cs.Verified[l.Stage]; !done && l.Live {
			current = &labs[i]
			break
		}
	}
	var frontierNext *labInfo
	if current == nil {
		for i, l := range labs {
			if _, done := cs.Verified[l.Stage]; !done && !closedSetup(l, cs.Verified) {
				frontierNext = &labs[i]
				break
			}
		}
	}

	// The arc line ("⋮ (24-lab arc …)") needs the catalog's marketed total —
	// the spec manifest lists only PUBLISHED labs, so a fresh machine that has
	// never run `sboot courses` would honestly but uselessly print "(3-lab
	// arc)". Fetch once when nothing is cached; the state cache serves every
	// later run, offline included, and a failed fetch just keeps the fallback.
	if st.Catalog == nil {
		catalog(st)
	}
	// MARKETED, like every other number on this screen (§14): the spec manifest
	// lists `00-welcome` and the catalog's total does not, so counting the manifest
	// rows printed "0 of 11 live labs verified" two lines above "(12-lab arc)" for
	// the first course with every lab published (dogfood F00-7). 11 is the count
	// the course is sold with, and the welcome lab keeps its row without joining it.
	listed := 0
	for _, l := range labs {
		if !isWelcomeLab(l.Stage) {
			listed++
		}
	}
	arcTotal := listed
	if st.Catalog != nil {
		for _, c := range st.Catalog.Courses {
			if c.ID == r.course && c.Total > arcTotal {
				arcTotal = c.Total
			}
		}
	}

	if jsonOut {
		rows := make([]map[string]any, 0, len(labs))
		for i := range labs {
			l := labs[i]
			row := map[string]any{"stage": l.Stage, "title": l.Title, "live": l.Live}
			if score, done := cs.Verified[l.Stage]; done {
				row["state"] = "verified"
				if score != "" {
					row["score"] = score
				}
			} else if current != nil && l.Stage == current.Stage {
				row["state"] = "current"
				lp := st.LastScore[r.course+"/"+l.Stage]
				if lp == "" && cs.Practice != nil {
					lp = cs.Practice[l.Stage]
				}
				if lp != "" {
					row["last_practice"] = lp
				}
				if failing, _ := st.lastFailed(r.course, l.Stage); len(failing) > 0 {
					row["failing"] = failing
				}
			} else {
				row["state"] = "locked"
			}
			rows = append(rows, row)
		}
		out := map[string]any{
			"command": "status", "in_repo": true, "course": r.course, "title": title,
			"live": live, "verified": verifiedLive, "labs": rows, "progress_source": src,
		}
		if current != nil {
			out["current"] = current.Stage
			next, _, url := currentNext(st, r.course, current.Stage)
			out["next"] = next
			if url != "" {
				out["complete_url"] = url
			}
		}
		return statusJSON(out)
	}

	p := painter(os.Stdout)

	head := r.course
	if title != "" {
		head = title + " — " + r.course
	}
	// Why progress is not live, in G721's words (QA WK1-C-1, G915): a 401 is
	// "not signed in", another answer only stale, and "offline" only when
	// nothing answered.
	suffix := ""
	switch src {
	case "cache":
		suffix = " · " + cacheLabel(progressErr)
	case "none":
		suffix = " · progress unknown (offline)"
		var ae *apiError
		if errors.As(progressErr, &ae) {
			suffix = " · progress unknown"
			if ae.status == http.StatusUnauthorized {
				suffix = " · progress unknown (not signed in)"
			}
		}
	}
	if labListOld[r.course] { // her progress answered and the list did not (G6999)
		suffix += " · lab list as of last sync"
	}
	counts := fmt.Sprintf("%d of %d live labs verified", verifiedLive, live)
	if verifiedLive == live && live > 0 {
		counts = p(ansiGreen, counts)
	}
	fmt.Printf("%s · %s%s\n\n", head, counts, p(ansiDim, suffix))

	width := 4
	for _, l := range labs {
		if closedSetup(l, cs.Verified) {
			continue
		}
		if n := len(labNumber(l.Stage)) + 1 + len(labSlug(l.Stage)); n > width {
			width = n
		}
	}
	width += 6

	shownAfterCurrent := 0
	hidden := 0
	for i := range labs {
		l := labs[i]
		if closedSetup(l, cs.Verified) {
			continue
		}
		label := labNumber(l.Stage) + " " + labSlug(l.Stage)
		_, done := cs.Verified[l.Stage]
		isCurrent := current != nil && l.Stage == current.Stage
		isFrontierNext := frontierNext != nil && l.Stage == frontierNext.Stage
		afterCurrent := current != nil && !done && !isCurrent

		switch {
		case done && isWelcomeLab(l.Stage):
			// The welcome lab's ✓ row is quiet (the mock's dim register): done,
			// permanent, outside the numerators — never the headline. Quiet, not
			// scoreless (R2-4, round-2 dogfood; same family as rust-for-systems R1-9):
			// this row alone dropped its n/n while every row under it showed one,
			// which reads as a difference in KIND that does not exist — the server
			// records the welcome lab's official score like any other's.
			v := "✓ verified"
			if score := cs.Verified[l.Stage]; score != "" {
				v += " " + score
			}
			// And SAYS it is outside the count (D-LINUX-9, 2026-09-13): this row sat
			// under "0 of 11 live labs verified" with a ✓ on it, and the header read
			// as wrong. The count is the marketed one and stays; the row explains.
			v += " · setup, outside the count"
			fmt.Printf("  %s\n", p(ansiDim, padTo(label, width)+v))
		case done:
			score := cs.Verified[l.Stage]
			v := "✓ verified"
			if score != "" {
				v += " " + score
			}
			fmt.Printf("  %s%s\n", padTo(label, width), p(ansiGreen, v))
		case isCurrent:
			status := "up next"
			lp := st.LastScore[r.course+"/"+l.Stage]
			if lp == "" && cs.Practice != nil {
				lp = cs.Practice[l.Stage] // fresh machine: the server remembers
			}
			if lp != "" {
				status = "last practice " + lp
				if failing, _ := st.lastFailed(r.course, l.Stage); len(failing) > 0 {
					// A run with nothing on the wire names no row (UXL3-1, G2828):
					// every row failed on that one fact, and `sboot hint` answers
					// with the course's no-output entry (G2538), so naming the
					// first row here blamed code that was right. The same predicate
					// as the hint's target, over the cached spec's hints: with no
					// such entry both name the first row.
					//
					// A run that counted nothing although the kernel printed something
					// (B115, G4313) names no row either: the engine's run gate failed
					// every row on one sentence, which the bare hint repeats.
					if st.countedNothingRun(r.course, l.Stage) != nil {
						status += " — " + p(ansiRed, "counted nothing")
					} else if noCheckTarget(st, cachedHints(r.course, l.Stage), r.course, l.Stage, failing) != "" {
						status += " — " + p(ansiRed, "no check reported")
					} else {
						status += " — " + p(ansiRed, failing[0]) + " failing"
					}
				}
			}
			fmt.Printf("%s %s%s\n", p(ansiAmber, "▸"), p(ansiAmber, padTo(label, width)), status)
		case isFrontierNext:
			note := fmt.Sprintf("next — not published yet (%d of %d live today)", live, arcTotal)
			if l.Live {
				note = "next"
			}
			fmt.Printf("%s %s%s\n", p(ansiAmber, "▸"), p(ansiAmber, padTo(label, width)), p(ansiDim, note))
		case afterCurrent && shownAfterCurrent == 0:
			shownAfterCurrent++
			note := "locked until " + labNumber(current.Stage) + " completes"
			if !l.Live {
				note += " · publishing soon"
			}
			fmt.Printf("  %s\n", p(ansiDim, padTo(label, width)+note))
		case afterCurrent:
			hidden++
		default: // unverified, not live, before any current — publishing soon
			fmt.Printf("  %s\n", p(ansiDim, padTo(label, width)+"not published yet"))
		}
	}
	if hidden > 0 || arcTotal > listed {
		arc := fmt.Sprintf("⋮  (%d-lab arc — labs open in order)", arcTotal)
		if current == nil { // nothing is locked by her, and the line below says the order
			arc = fmt.Sprintf("⋮  (%d-lab arc)", arcTotal)
		}
		fmt.Printf("  %s\n", p(ansiDim, arc))
	}
	fmt.Println()

	switch {
	case current != nil:
		next, why, url := currentNext(st, r.course, current.Stage)
		fmt.Printf("next:  %s%s%s\n", p(ansiGreen, next), strings.Repeat(" ", max(3, 25-len(next))), p(ansiDim, why))
		if url != "" {
			// Graded and passed: the page Complete is on, where `stuck:` would be;
			// there is nothing left to be stuck on (G972).
			fmt.Printf("       %s\n", url)
		} else {
			fmt.Printf("stuck: sboot hint · read: %s/courses/%s/stages/%s\n", siteURL(), r.course, current.Stage)
		}
	default:
		// Nothing left on this list. The list and the catalogue here can both be old, so this speaks of
		// the labs on the list and the order labs open in: never that the course is complete, that a lab
		// is closed or that somebody is building it (G6998; the PM's words, 2026-12-26).
		lead := "next"
		switch {
		case frontierNext != nil:
			fmt.Printf("lab %s is next; labs open in order as they land.\n", labNumber(frontierNext.Stage))
			lead = "meanwhile"
		case !anyVerified(labs, cs.Verified): // an empty list
		case arcTotal > listed:
			fmt.Println("all listed labs verified. new labs open in order as they land.")
			lead = "meanwhile"
		default:
			fmt.Println("all listed labs verified. Nice work.")
		}
		fmt.Printf("%s: %s            %s\n", lead, p(ansiGreen, "sboot courses"), p(ansiDim, "# the catalog + your progress"))
	}
	return 0
}

func anyVerified(labs []labInfo, verified map[string]string) bool {
	return slices.ContainsFunc(labs, func(l labInfo) bool { _, done := verified[l.Stage]; return done })
}

// currentNext is the in-workspace screen's next move on the current lab: `sboot
// test`, or — when the last practice run scored full marks with nothing failing —
// the `sboot submit <stage>` that run itself just named (QA WK1-C-6, G920), or —
// once an official grade on it PASSED and the lab is not yet Completed — Complete
// on the lab page, the only writer of a completion (QA DC16B-1, G972). url is that
// page (the submission's Code Review deep link), "" for the other two.
//
// The submitted state beats the practice score either way: a passed official grade
// stands whatever this machine ran since, and a second submit finishes nothing.
//
// The nudge comes off a run on THIS machine (G960): the server's practice row may
// be another machine's, and a fresh clone of the workspace is a tree of stubs
// whose `lastFailed` is empty only because nothing ran here. So only the local
// score (state.json's, written by every graded run here) is read; the progress
// list's ticks keep their own fallback to the server's.
func currentNext(st *guidanceState, course, stage string) (next, why, url string) {
	if cs := st.Sync[course]; cs != nil {
		if g := cs.Submitted[stage]; g != nil {
			why = "# official grade passed — Complete finishes the lab"
			if g.Score != "" {
				why = "# official grade " + g.Score + " passed — Complete finishes the lab"
			}
			url = g.URL
			if url == "" {
				url = fmt.Sprintf("%s/courses/%s/stages/%s", siteURL(), course, stage)
			}
			return "press Complete on the lab page", why, url
		}
	}
	lp := st.LastScore[course+"/"+stage]
	var got, of int
	if n, _ := fmt.Sscanf(lp, "%d/%d", &got, &of); n == 2 && of > 0 && got == of {
		if failing, _ := st.lastFailed(course, stage); len(failing) == 0 {
			return "sboot submit " + stage, "# practice passed — the official grade", ""
		}
	}
	return "sboot test", "# grades " + stage, ""
}

// outOfRepoStatus is the S2/B3 view: who you are, your courses, how to start.
func outOfRepoStatus(st *guidanceState, jsonOut bool) int {
	var handle string
	var started []string
	src := "none"
	d, fetchErr := fetchCompletions("")
	if fetchErr == nil {
		src = "server"
		handle = d.handle
		started = startedCourses(d)
		for _, c := range started {
			// A started course has rows in the answer by construction.
			st.mergeSync(c, syncFromAttempts(d, c), d.handle, true)
		}
	} else {
		debugf("completions fetch skipped (%v)", fetchErr)
		if len(st.Sync) > 0 {
			src = "cache"
			for c := range st.Sync {
				started = append(started, c)
			}
			sort.Slice(started, func(i, j int) bool {
				si, sj := st.Sync[started[i]], st.Sync[started[j]]
				if si.SyncedAt != sj.SyncedAt {
					return si.SyncedAt > sj.SyncedAt
				}
				return started[i] < started[j]
			})
		}
	}
	cat, catSrc := catalog(st)

	if jsonOut {
		return statusJSON(map[string]any{
			"command": "status", "in_repo": false, "handle": handle,
			"started": started, "catalog": cat, "progress_source": src, "catalog_source": catSrc,
		})
	}

	p := painter(os.Stdout)
	header := "sboot " + version
	switch {
	case handle != "":
		header += " · connected as " + p(ansiAmber, "@"+handle)
	case src == "cache":
		header += p(ansiDim, " · "+cacheLabel(fetchErr))
	}
	fmt.Println(header)
	fmt.Println()

	idW, titleW := courseColumns(cat, started)
	if len(started) > 0 {
		fmt.Println("no course workspace here — your courses:")
		fmt.Println()
		for _, line := range yourCourseRows(p, st, cat, started, idW, titleW) {
			fmt.Println(line)
		}
		fmt.Println()
		fmt.Printf("next:  cd into a course workspace — bare %s orients you there\n", p(ansiGreen, "sboot"))
		fmt.Printf("more:  sboot courses · read: %s/courses\n", siteURL())
		return 0
	}

	fmt.Println("no course workspace here yet.")
	fmt.Println()
	if len(cat) == 0 {
		fmt.Printf("the catalog could not be reached — browse it at %s/courses\n\n", siteURL())
		// No folder is named here: it is `sourceboot-<id>` for whichever course the
		// learner picks, and this line does not know which one that will be.
		fmt.Printf("next:  %s        %s\n", p(ansiGreen, "sboot start <id>"), p(ansiDim, "# unpacks a course into its own folder"))
		fmt.Printf("read:  %s/courses\n", siteURL())
		return 0
	}
	// Every catalog row, so no "(more in development — `sboot courses` lists
	// everything)" under it: that list is this one (QA WK1-C-8, G922).
	for _, line := range catalogRows(p, cat, nil, idW, titleW) {
		fmt.Println(line)
	}
	fmt.Println()
	first := firstLive(cat)
	fmt.Printf("next:  %s        %s\n", p(ansiGreen, "sboot start "+first), p(ansiDim, "# unpacks the course into its own folder"))
	fmt.Printf("read:  %s/courses\n", siteURL())
	return 0
}

func firstLive(cat []catalogCourse) string {
	for _, c := range sortCatalog(cat) {
		if c.Live > 0 {
			return c.ID
		}
	}
	return "<id>"
}

// courseColumns computes the shared id/title column widths across every row a
// screen will print — the started rows AND the catalog rows — so the two
// sections line up the way the tiles do.
func courseColumns(cat []catalogCourse, started []string) (idW, titleW int) {
	byID := map[string]catalogCourse{}
	for _, c := range cat {
		byID[c.ID] = c
	}
	consider := func(id, title string) {
		if title == "" {
			title = id
		}
		if len(id) > idW {
			idW = len(id)
		}
		if n := len([]rune(title)); n > titleW {
			titleW = n
		}
	}
	for _, c := range cat {
		consider(c.ID, c.Title)
	}
	for _, id := range started {
		consider(id, byID[id].Title)
	}
	return idW + 3, titleW + 4
}

// freeLabel is what a course row says about its price, and it has THREE answers,
// not one: *free course* when every live lab is free, *first N free* when some
// are, and nothing at all when none are.
//
// The CLI printed `first 7 free` unconditionally on a course whose seven live labs
// are all free (D-MACOS-8, macOS lap) — the "first N free" template implemented
// without the branch the web has had since the free-course epoch (lib/catalog.ts
// isFreeCourse / freeMarketedCount, 2026-09-01). It undersells the offer on the
// one surface a learner is looking at while they work.
//
// Derived from the two numbers `/api/v1/courses` already sends, so no field was
// added to an append-only API and a second free course needs no CLI release. `live`
// is the MARKETED count on that route (a `00-*` setup lab sits outside it), which
// is the same numerator the web's own derivation uses — the two cannot drift while
// they read the same field.
//
// N is clamped to what is live, for the same reason the web clamps it: a manifest
// whose free floor is wider than its published labs must never print a number a
// learner cannot find labs for. A course with nothing live says nothing at all —
// "free course" over an empty syllabus is a promise about nothing.
func freeLabel(c catalogCourse) string {
	if c.Live <= 0 || c.FreeStages <= 0 {
		return ""
	}
	if c.FreeStages >= c.Live {
		return "free course"
	}
	return fmt.Sprintf("first %d free", c.FreeStages)
}

// catalogRows renders catalog lines (minus `skip`), live ones bright, the rest
// dim with their status. Widths come from courseColumns so parallel sections
// align.
func catalogRows(p func(string, string) string, cat []catalogCourse, skip map[string]bool, idW, titleW int) (lines []string) {
	sorted := sortCatalog(cat)
	for _, c := range sorted {
		if skip[c.ID] {
			continue
		}
		title := c.Title
		if title == "" {
			title = c.ID
		}
		if c.Live > 0 {
			meta := fmt.Sprintf("%d live", c.Live)
			if c.Total > c.Live {
				meta = fmt.Sprintf("%d of %d live", c.Live, c.Total)
			}
			if label := freeLabel(c); label != "" {
				meta += " · " + label
			}
			lines = append(lines, "  "+p(ansiAmber, padTo(c.ID, idW))+padTo(title, titleW)+meta)
		} else {
			status := strings.ReplaceAll(c.Status, "-", " ")
			if status == "" {
				status = "coming soon"
			}
			lines = append(lines, "  "+p(ansiDim, padTo(c.ID, idW)+padTo(title, titleW)+status))
		}
	}
	return lines
}

// yourCourseRows renders the started-course rows (the B3 shape, shared by the
// out-of-repo status and `sboot courses`). Widths come from courseColumns so
// the section lines up with the catalog below it.
func yourCourseRows(p func(string, string) string, st *guidanceState, cat []catalogCourse, started []string, idW, titleW int) []string {
	byID := map[string]catalogCourse{}
	for _, c := range cat {
		byID[c.ID] = c
	}
	var out []string
	for _, id := range started {
		c := byID[id]
		title := c.Title
		if title == "" {
			title = id
		}
		cs := st.Sync[id]
		verified := 0
		lastAttempt := ""
		if cs != nil {
			// Count against the catalog's marketed `live` (numbered labs only),
			// so a verified welcome lab must not enter this numerator either.
			for stage := range cs.Verified {
				if !isWelcomeLab(stage) {
					verified++
				}
			}
			lastAttempt = cs.LastAttempt
		}
		var meta string
		switch {
		case c.Live > 0 && verified >= c.Live:
			meta = p(ansiGreen, fmt.Sprintf("%d of %d live verified ✓", verified, c.Live)) + " · frontier"
		case c.Live > 0:
			meta = p(ansiGreen, fmt.Sprintf("%d of %d live verified", verified, c.Live))
			if lastAttempt != "" {
				meta += " · lab " + labNumber(lastAttempt) + " in progress"
			}
		default:
			meta = fmt.Sprintf("%d verified", verified)
			if lastAttempt != "" {
				meta += " · lab " + labNumber(lastAttempt) + " in progress"
			}
		}
		out = append(out, p(ansiAmber, "▸ "+padTo(id, idW))+padTo(title, titleW)+meta)
	}
	return out
}

// ── sboot courses ───────────────────────────────────────────────────────────────

func runCourses() int {
	st := loadState()
	defer saveQuietly(st)

	var started []string
	progressSrc := "none"
	d, fetchErr := fetchCompletions("")
	if fetchErr == nil {
		progressSrc = "server"
		started = startedCourses(d)
		for _, c := range started {
			// A started course has rows in the answer by construction.
			st.mergeSync(c, syncFromAttempts(d, c), d.handle, true)
		}
	} else {
		debugf("completions fetch skipped (%v)", fetchErr)
		if len(st.Sync) > 0 {
			progressSrc = "cache"
			for c := range st.Sync {
				started = append(started, c)
			}
			sort.Strings(started)
		}
	}
	cat, catSrc := catalog(st)
	p := painter(os.Stdout)

	if len(cat) == 0 && len(started) == 0 {
		fmt.Fprintf(os.Stderr, "sboot: the catalog is unreachable and nothing is cached yet.\n")
		fmt.Fprintf(os.Stderr, "sboot: browse it at %s/courses\n", siteURL())
		return 1
	}

	note := ""
	switch {
	case catSrc == "cache": // the public catalog did not answer either
		note = " · offline — as of last sync"
	case progressSrc == "cache":
		note = " · " + cacheLabel(fetchErr) // G750
	}

	idW, titleW := courseColumns(cat, started)
	if len(started) > 0 {
		fmt.Printf("your courses%s\n\n", p(ansiDim, note))
		for _, line := range yourCourseRows(p, st, cat, started, idW, titleW) {
			fmt.Println(line)
		}
		fmt.Println()
		if len(cat) > 0 {
			skip := map[string]bool{}
			for _, id := range started {
				skip[id] = true
			}
			rows := catalogRows(p, cat, skip, idW, titleW)
			if len(rows) > 0 {
				fmt.Println("catalog")
				for _, line := range rows {
					fmt.Println(line)
				}
				fmt.Println()
			}
		}
		fmt.Printf("start another:  sboot start <id> %s\n", p(ansiDim, "· details: "+siteURL()+"/courses"))
		return 0
	}

	fmt.Printf("catalog — %s/courses%s\n\n", siteURL(), p(ansiDim, note))
	rows := catalogRows(p, cat, nil, idW, titleW)
	for _, line := range rows {
		fmt.Println(line)
	}
	fmt.Println()
	fmt.Printf("start one:  %s        %s\n", p(ansiGreen, "sboot start <id>"),
		p(ansiDim, "# e.g. sboot start "+firstLive(cat)))
	return 0
}

func statusJSON(v map[string]any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	fmt.Println(string(b))
	return 0
}
