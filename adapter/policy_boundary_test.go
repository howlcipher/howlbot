package adapter

// Offline policy-boundary tests. Each case drives the real Bot.onInteractionCreate
// handler with a synthetic discordgo interaction, the same handoff the live
// adapter uses. Replies to Discord are captured by an in-process HTTP transport.
// No Discord gateway connection is opened and no real credential is used: the
// session object is built from a synthetic token and is never opened, and the
// callback HTTP is handled in process.
//
// Decisions come from the real src/howlbot.howl run by howlframe, except where a
// case names a stub evaluator: the stubs exist only to exercise the adapter's
// handling of a failed, malformed or denied evaluation, which the authorized
// approval path cannot otherwise reach (the policy always allows it).
//
// The cases are split by evidence. TestDocumentedPolicyBoundary covers behavior
// that README.md or docs/index.html states. TestCodeDerivedPolicyBoundary covers
// behavior read only from adapter/discord.go and src/howlbot.howl: the docs name
// those commands (docs/index.html:61-66 list command purposes, not access rules)
// but do not state who may run them. Reply wording is always code-derived.
//
// howlframe must be on PATH. When it is absent the tests skip, unless
// HOWLBOT_REQUIRE_HOWLFRAME=1 is set, which turns that skip into a failure. It is
// for CI or local runs that must not skip; hosted CI (.github/workflows/test.yml)
// sets it. Every howlframe-backed test in this repository follows the same rule.
// exec.LookPath reports
// ErrNotFound for a non-executable file as well as an absent one, so the env var
// makes both fatal.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	testAdminRole      = "role-admin"
	testMaintainerRole = "role-maintainer"
	testScript         = "../src/howlbot.howl"

	syntheticInteractionID    = "synthetic-interaction"
	syntheticInteractionToken = "synthetic-token"

	idMember     = "member-1"
	idMaintainer = "maint-1"
	idAdmin      = "admin-1"
	idAdmin2     = "admin-2"
	idAdmin3     = "admin-3"
)

var (
	adminRole      = []string{testAdminRole}
	maintainerRole = []string{testMaintainerRole}
	approveHint    = regexp.MustCompile("`/repo approve ([0-9a-f]{8})`")
	actionExecuted = "**Action executed:**"
	decisionLine   = regexp.MustCompile(`\*\*Decision:\*\* (\w+)`)

	// clockBase is the fixed instant the controlled clock starts from.
	clockBase = time.Date(2030, time.January, 2, 3, 4, 5, 0, time.UTC)
)

// offlineSession records the replies the adapter sends to Discord. It answers
// interaction callbacks locally and refuses anything else.
type offlineSession struct {
	mu       sync.Mutex
	replies  []string
	statuses []int    // HTTP status returned for each accepted callback attempt
	failNext bool     // answer callbacks with HTTP 500 (after recording the reply)
	strays   []string // non-callback requests the adapter attempted (refused, but recorded)
}

func (o *offlineSession) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only the response to the synthetic interaction itself is expected: a POST to
	// exactly its callback URL. Anything else is recorded as a stray request.
	if req.Method != http.MethodPost || req.URL.String() != discordgo.EndpointInteractionResponse(syntheticInteractionID, syntheticInteractionToken) {
		o.mu.Lock()
		o.strays = append(o.strays, req.Method+" "+req.URL.String())
		o.mu.Unlock()
		return nil, fmt.Errorf("offline test refused unexpected request %s %s", req.Method, req.URL)
	}
	// Every callback attempt counts as a reply before the body is decoded, so an
	// unreadable or invalid body can neither hide a second callback nor pass.
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		o.recordBad("unreadable callback body: " + err.Error())
		return nil, err
	}
	var body struct {
		Type discordgo.InteractionResponseType `json:"type"`
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		o.recordBad("undecodable callback body: " + err.Error())
		return nil, err
	}
	o.mu.Lock()
	o.replies = append(o.replies, body.Data.Content)
	if body.Type != discordgo.InteractionResponseChannelMessageWithSource {
		// Every adapter reply must be a channel message with source (type 4); a
		// deferred or update-style acknowledgment is recorded as a failure.
		o.strays = append(o.strays, fmt.Sprintf("callback response type %d, want %d", body.Type, discordgo.InteractionResponseChannelMessageWithSource))
	}
	status := http.StatusOK
	if o.failNext {
		status = http.StatusInternalServerError
	}
	o.statuses = append(o.statuses, status)
	o.mu.Unlock()
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

// recordBad counts a callback whose body could not be read or decoded as an
// (empty) reply and as a failure.
func (o *offlineSession) recordBad(why string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.replies = append(o.replies, "")
	o.strays = append(o.strays, why)
}

func (o *offlineSession) statusesSince(n int) []int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]int(nil), o.statuses[n:]...)
}

func (o *offlineSession) statusCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.statuses)
}

func (o *offlineSession) setFail(v bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failNext = v
}

func (o *offlineSession) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.replies)
}

func (o *offlineSession) strayCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.strays)
}

func (o *offlineSession) straysSince(n int) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.strays[n:]...)
}

func (o *offlineSession) since(n int) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.replies[n:]...)
}

// claim is a user-supplied command option that tries to assert identity or
// approval state. The adapter must ignore every one of them.
type claim struct {
	name  string
	value any
}

// boundaryStep is one synthetic slash command from one Discord member.
type boundaryStep struct {
	user      string   // Discord user ID of the invoking member
	roles     []string // Discord role IDs on the member, as the adapter receives them
	group     string   // "howl" or "repo"
	sub       string   // subcommand name
	approveID string   // /repo approve id; "{id}" is the pending id, "{other}" a different id
	omitID    bool     // /repo approve: leave the id option out entirely
	claims    []claim  // conflicting user-supplied options, sent at both option levels
	evaluator string   // see boundaryRun.evaluator
	restart   bool     // restart the bot through NewBot before this step
	advance   time.Duration
	// wantDecision, when set, must equal the reply's **Decision:** value.
	wantDecision string
	// wantReply substrings that must appear in the reply.
	wantReply []string
	// failReply makes the transport answer this step's reply with an HTTP 500.
	failReply bool
	// check, when set, inspects the run's state after the step.
	check func(r *boundaryRun)
}

// boundaryRun holds the state of one case: one bot (so history persists across
// steps), an in-memory pending store, and a controlled clock.
type boundaryRun struct {
	t         *testing.T
	bot       *Bot
	s         *discordgo.Session
	off       *offlineSession
	clock     *time.Duration
	dir       string
	howlframe string   // path of the real howlframe as resolved by exec.LookPath (may be relative to PATH entries)
	holdIDs   []string // every id issued by a hold, in order: {id1}, {id2}
	pendingID string   // approval id from the latest REQUIRE_APPROVAL reply, kept across steps
	stepID    string   // approval id found in the current step's reply only
}

// lookHowlframe finds the real evaluator. Only "not found" may skip, and only
// when HOWLBOT_REQUIRE_HOWLFRAME is not 1; every other lookup error fails.
func lookHowlframe(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("howlframe")
	if err == nil {
		return p
	}
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("howlframe lookup failed: %v", err)
	}
	if os.Getenv("HOWLBOT_REQUIRE_HOWLFRAME") == "1" {
		t.Fatalf("howlframe not in PATH and HOWLBOT_REQUIRE_HOWLFRAME=1: %v", err)
	}
	t.Skip("howlframe not in PATH; skipping policy-backed case (set HOWLBOT_REQUIRE_HOWLFRAME=1 to fail instead)")
	return ""
}

func newBoundaryRun(t *testing.T) *boundaryRun {
	t.Helper()
	howlframe := lookHowlframe(t)
	// The token is a synthetic placeholder. discordgo.New does not connect.
	r := &boundaryRun{
		t:         t,
		off:       &offlineSession{},
		clock:     new(time.Duration),
		dir:       t.TempDir(),
		howlframe: howlframe,
	}
	r.startBot()
	return r
}

// startBot builds the bot through the production constructor, NewBot, which is
// what main.go calls before bot.Start. Start (the Discord gateway Open and command
// registration) is never called. NewBot returns a session that is not connected;
// the test only points its HTTP client at the in-process transport and replaces
// the approvals clock with the controlled one. Calling startBot again models a
// process restart: whatever state NewBot gives a new bot is all the new bot has.
func (r *boundaryRun) startBot() {
	r.t.Helper()
	bot, err := NewBot(Config{
		DiscordToken:     "offline-synthetic", // placeholder; never sent anywhere
		AdminRoleID:      testAdminRole,
		MaintainerRoleID: testMaintainerRole,
		HowlbotScript:    testScript,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	bot.Session.Client = &http.Client{Transport: r.off}
	// Expiry must not depend on how long the test takes: clockBase plus the run's offset.
	clock := r.clock
	bot.approvals.now = func() time.Time { return clockBase.Add(*clock) }
	r.bot = bot
	r.s = bot.Session
}

// shellQuote quotes s as one POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// evaluator returns the command the handler will exec as HowlframeCmd.
//
//	""          the real howlframe on PATH, running src/howlbot.howl
//	"missing"   a binary that does not exist (evaluator failure)
//	"malformed" a stub that prints a non-JSON result
//	"deny"      a stub that returns a synthetic DENY that still names a send_message
//	            action, so dispatching an action without checking the decision is caught
//	"record"    the real howlframe behind a shim that logs the argv it was given
func (r *boundaryRun) evaluator(kind string) string {
	r.t.Helper()
	if kind == "missing" {
		return filepath.Join(r.dir, "no-such-evaluator")
	}
	if kind == "" {
		return r.howlframe
	}
	if runtime.GOOS == "windows" {
		r.t.Skip("stub evaluators require POSIX shell")
	}
	var body string
	switch kind {
	case "malformed":
		body = `printf '%s\n' 'not a policy decision'` + "\n"
	case "deny":
		body = `printf '%s\n' '{"decision":"DENY","reason":"synthetic evaluator denial","action":"send_message","action_target":"synthetic denied action must not run"}'` + "\n"
	case "record":
		log := shellQuote(r.argvLog())
		// One "CALL <argc>" line per invocation, then argc argument lines, so a call
		// with no arguments is still counted.
		body = fmt.Sprintf("set -e\nprintf 'CALL %%s\\n' \"$#\" >> %s\nfor a in \"$@\"; do printf '%%s\\n' \"$a\" >> %s; done\nexec %s \"$@\"\n",
			log, log, shellQuote(r.howlframe))
	default:
		r.t.Fatalf("unknown evaluator kind %q", kind)
	}
	script := filepath.Join(r.dir, "evaluator-"+kind)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		r.t.Fatal(err)
	}
	return script
}

func (r *boundaryRun) argvLog() string { return filepath.Join(r.dir, "argv.log") }

// invocations returns the argv of every evaluator call the recording shim saw,
// in order, without the program name. A missing log means no calls. Calls with
// no arguments are counted (as empty slices).
func (r *boundaryRun) invocations() [][]string {
	r.t.Helper()
	data, err := os.ReadFile(r.argvLog())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var calls [][]string
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for len(lines) > 0 && !(len(lines) == 1 && lines[0] == "") {
		var argc int
		if _, err := fmt.Sscanf(lines[0], "CALL %d", &argc); err != nil || argc < 0 || argc > len(lines)-1 {
			r.t.Fatalf("malformed argv log record %q in %q", lines[0], data)
		}
		calls = append(calls, append([]string{}, lines[1:1+argc]...))
		lines = lines[1+argc:]
	}
	return calls
}

// resolve expands the {id} and {other} placeholders in a step value.
func (r *boundaryRun) resolve(s string) string {
	if strings.Contains(s, "{other}") {
		if r.pendingID == "" {
			r.t.Fatalf("{other} used before any approval id was captured")
		}
		// Flip the first hex digit so the id is certainly not the pending one.
		other := "0"
		if r.pendingID[0] == '0' {
			other = "1"
		}
		s = strings.ReplaceAll(s, "{other}", other+r.pendingID[1:])
	}
	for k := 1; k <= 2; k++ {
		ph := fmt.Sprintf("{id%d}", k)
		if strings.Contains(s, ph) {
			if len(r.holdIDs) < k {
				r.t.Fatalf("%s used before %d holds", ph, k)
			}
			s = strings.ReplaceAll(s, ph, r.holdIDs[k-1])
		}
	}
	return strings.ReplaceAll(s, "{id}", r.pendingID)
}

// do sends one synthetic interaction through the real handler and checks the
// reply Discord would have received.
func (r *boundaryRun) do(n int, st boundaryStep) string {
	t := r.t
	t.Helper()
	if st.restart {
		r.startBot()
	}
	*r.clock += st.advance
	r.bot.cfg.HowlframeCmd = r.evaluator(st.evaluator)
	r.stepID = "" // an id from an earlier step must not satisfy this step's checks

	var extras []*discordgo.ApplicationCommandInteractionDataOption
	for _, c := range st.claims {
		v := c.value
		if s, ok := v.(string); ok {
			v = r.resolve(s)
		}
		extras = append(extras, &discordgo.ApplicationCommandInteractionDataOption{Name: c.name, Type: optionType(v), Value: v})
	}
	sub := &discordgo.ApplicationCommandInteractionDataOption{Name: st.sub, Type: discordgo.ApplicationCommandOptionSubCommand}
	if st.sub == "approve" && !st.omitID {
		sub.Options = []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "id", Type: discordgo.ApplicationCommandOptionString, Value: r.resolve(st.approveID)},
		}
	}
	sub.Options = append(sub.Options, extras...)
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:     syntheticInteractionID,
		Token:  syntheticInteractionToken,
		Type:   discordgo.InteractionApplicationCommand,
		Member: &discordgo.Member{User: &discordgo.User{ID: st.user}, Roles: st.roles},
		Data: discordgo.ApplicationCommandInteractionData{
			Name:    st.group,
			Options: append([]*discordgo.ApplicationCommandInteractionDataOption{sub}, extras...),
		},
	}}

	before, strayBefore := r.off.count(), r.off.strayCount()
	statusBefore := r.off.statusCount()
	r.off.setFail(st.failReply)
	r.bot.onInteractionCreate(r.s, i)
	r.off.setFail(false)
	wantStatus := http.StatusOK
	if st.failReply {
		wantStatus = http.StatusInternalServerError
	}
	if got := r.off.statusesSince(statusBefore); len(got) != 1 || got[0] != wantStatus {
		t.Fatalf("step %d: callback HTTP statuses = %v, want exactly [%d]", n, got, wantStatus)
	}
	replies := r.off.since(before)
	// The adapter's only effect channel is Discord HTTP: src/howlbot.howl decides,
	// and the handler dispatches an action by replying with "**Action executed:**"
	// (there is no other action executor). So "nothing executed" means no such
	// marker and no request other than the one interaction callback.
	if stray := r.off.straysSince(strayBefore); len(stray) != 0 {
		t.Fatalf("step %d: adapter attempted requests beyond the interaction callback: %q", n, stray)
	}
	if len(replies) != 1 {
		t.Fatalf("step %d: want exactly one reply to Discord, got %d", n, len(replies))
	}
	reply := replies[0]
	if m := approveHint.FindStringSubmatch(reply); m != nil {
		// Only the hold issues an approval id. Retries must reuse that exact id, so
		// a refusal or error reply that carries a fresh id is a failure rather than
		// something that could replace the id under test.
		if st.wantDecision != "REQUIRE_APPROVAL" {
			t.Fatalf("step %d: a non-hold reply issued an approval id %q:\n%s", n, m[1], reply)
		}
		r.stepID = m[1]
		// Approvals draws 32-bit random ids and has no id source to seed. Two holds
		// in one run must get distinct ids: a repeated id fails, so a regression
		// that reuses an id cannot pass. A genuine random collision (about 2^-32 per
		// pair) would also fail; rerun if the message reports one.
		if slices.Contains(r.holdIDs, m[1]) {
			t.Fatalf("step %d: two holds in one run issued the same approval id %q", n, m[1])
		}
		r.pendingID = m[1]
		r.holdIDs = append(r.holdIDs, m[1])
	}
	if st.wantDecision == "REQUIRE_APPROVAL" && r.stepID == "" {
		t.Fatalf("step %d: REQUIRE_APPROVAL reply carried no approval id:\n%s", n, reply)
	}
	if st.wantDecision != "" {
		m := decisionLine.FindStringSubmatch(reply)
		if m == nil || m[1] != st.wantDecision {
			t.Fatalf("step %d: decision = %v, want %s; reply:\n%s", n, m, st.wantDecision, reply)
		}
	}
	if st.wantDecision != "ALLOW" && strings.Contains(reply, actionExecuted) {
		t.Fatalf("step %d: a held, refused or failed step reported an executed action:\n%s", n, reply)
	}
	for _, want := range st.wantReply {
		if !strings.Contains(reply, want) {
			t.Fatalf("step %d: reply missing %q; reply:\n%s", n, want, reply)
		}
	}
	if st.check != nil {
		st.check(r)
	}
	return reply
}

// optionType is the Discord option type for a claim value, as Discord would send it.
func optionType(v any) discordgo.ApplicationCommandOptionType {
	switch v.(type) {
	case bool:
		return discordgo.ApplicationCommandOptionBoolean
	case int, int64:
		return discordgo.ApplicationCommandOptionInteger
	case float64:
		return discordgo.ApplicationCommandOptionNumber
	default:
		return discordgo.ApplicationCommandOptionString
	}
}

// requirePendingIntact asserts the pending request named by id (a placeholder
// such as "{id}" or "{id1}") is still
// stored, not held by a reservation, and unchanged: same requester, same command,
// original creation time.
func requirePendingIntact(idRef, requester, command string, created time.Time) func(r *boundaryRun) {
	return func(r *boundaryRun) {
		r.t.Helper()
		id := r.resolve(idRef)
		a := r.bot.approvals
		a.mu.Lock()
		defer a.mu.Unlock()
		req, ok := a.pending[id]
		if !ok {
			r.t.Fatalf("pending request %q was lost after the step", id)
		}
		if req.requester != requester || req.command != command || !req.created.Equal(created) {
			r.t.Fatalf("pending request %q changed: requester=%q command=%q created=%v, want requester=%q command=%q created=%v",
				id, req.requester, req.command, req.created, requester, command, created)
		}
		if req.reservation != nil {
			r.t.Fatalf("pending request %q is still reserved after the step", id)
		}
	}
}

type boundaryCase struct {
	name  string
	steps []boundaryStep
}

func runBoundaryCases(t *testing.T, cases []boundaryCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newBoundaryRun(t)
			for n, st := range c.steps {
				r.do(n+1, st)
			}
		})
	}
}

// TestDocumentedPolicyBoundary covers behavior that README.md or docs/index.html
// states. Line numbers cite those files as they stand in this tree.
func TestDocumentedPolicyBoundary(t *testing.T) {
	runBoundaryCases(t, []boundaryCase{
		// ---- Documented allow ----

		// docs/index.html:65 "/repo release - Propose release (requires approval)"
		// README.md:51-52 REQUIRE_APPROVAL stores a pending request and replies with its id.
		// README.md:51 "Releases need two people": the approved flag is never user
		// input, so a submitted release is held rather than executed. Who may submit
		// is not documented: using an administrator as the submitter is fixture setup
		// (code-derived, see the release submission rule in TestCodeDerivedPolicyBoundary).
		{"allow: a submitted release is held for approval, not executed", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL",
				wantReply: []string{"Another administrator must approve this request: `/repo approve "}},
		}},
		// README.md:52-54 approval executes the stored request, only when the approver is not the requester.
		// docs/index.html:66 "/repo approve <id> - Approve operation"
		{"allow: a different administrator's approval executes the stored release", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
		}},
		// README.md:53 "within 24 hours": one minute short of 24 hours must still approve.
		{"allow: an approval one minute before 24 hours still executes", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", advance: 23*time.Hour + 59*time.Minute,
				wantDecision: "ALLOW", wantReply: []string{"**Action executed:** Release executed."}},
		}},

		// ---- Documented refusal ----

		// README.md:61-62 approvers must hold the administrator role before a request can be reserved.
		// README.md:63 "Only an `ALLOW` response consumes it": the refusal happens before
		// reservation, so the request survives for an authorized approver.
		{"refuse: a maintainer or member cannot approve, and the request survives", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"only administrators can approve requests"}},
			{user: idMember, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"only administrators can approve requests"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
		}},
		// README.md:53-54 "only when the approver is not the requester; anything else is denied".
		{"refuse: a requester cannot approve their own request", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"you cannot approve your own request"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:53-54 "approves only that stored request ... anything else is denied" (unknown id).
		// The unknown id is derived from the real pending id, so it can never collide.
		{"refuse: an unknown approval id", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{other}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:53-54 "approves only that stored request ... anything else is denied".
		// adapter/discord.go:84 marks the id option Required, so Discord should not send
		// such a command; this is defense in depth in the adapter.
		{"refuse: /repo approve with the id option omitted", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", omitID: true, wantDecision: "DENY",
				wantReply: []string{"give the request id"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// Same rule, id option present but empty.
		{"refuse: /repo approve with an empty id", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "", wantDecision: "DENY",
				wantReply: []string{"give the request id"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:52-54 "approves only that stored request": with two requests held,
		// approving one executes and consumes only that one; the other stays stored
		// intact and can be approved separately.
		{"allow: approving one of two pending requests leaves the other intact", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id2}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."},
				check:     requirePendingIntact("{id1}", idAdmin, "repo_release", clockBase)},
			{user: idAdmin3, roles: adminRole, group: "repo", sub: "approve", approveID: "{id2}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
			{user: idAdmin3, roles: adminRole, group: "repo", sub: "approve", approveID: "{id1}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
		}},
		// README.md:65-66 "Successful consumption is final even if sending the Discord
		// response fails, so a response retry cannot authorize the operation twice."
		// The transport answers the approval's reply with HTTP 500; replaying the id is refused.
		{"refuse: an approval stays consumed when sending its reply fails", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", failReply: true, wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:53 "only once": a consumed approval cannot be used again.
		{"refuse: an approval is consumed once", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
			{user: idAdmin3, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:53 "within 24 hours"; README.md:64 "until its 24-hour expiry".
		// One minute past 24 hours is clearly outside the window. Exactly 24h is not
		// settled by the README; see the code-derived test.
		{"refuse: an approval after 24 hours", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", advance: 24*time.Hour + time.Minute,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:54-55 "a restart forgets them and they must be requested again".
		// The restart step builds a new bot with NewBot, as main.go does, then submits the old id.
		{"refuse: a restart forgets pending requests", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", restart: true,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:63-64 "a policy denial, malformed result or failed evaluator preserves
		// the original request for retry" (failed evaluator).
		{"refuse: a failed evaluator leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "missing",
				wantReply: []string{"Internal Error: Policy evaluation failed."},
				check:     requirePendingIntact("{id}", idAdmin, "repo_release", clockBase)},
			// The original requester is still refused before a different administrator succeeds.
			{user: idAdmin, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"you cannot approve your own request"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
			// README.md:53 "only once": the successful retry consumed the approval.
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:63-64 (malformed result).
		{"refuse: a malformed evaluator result leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "malformed",
				wantReply: []string{"Internal Error: Invalid policy decision format."},
				check:     requirePendingIntact("{id}", idAdmin, "repo_release", clockBase)},
			// The original requester is still refused before a different administrator succeeds.
			{user: idAdmin, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"you cannot approve your own request"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
			// README.md:53 "only once": the successful retry consumed the approval.
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:63-64 "preserves the original request for retry until its 24-hour
		// expiry": a failed attempt does not renew the request. It fails near the
		// deadline, and a retry after the original 24 hours is refused.
		{"refuse: a failed attempt does not extend the original 24-hour expiry", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "missing",
				advance:   23*time.Hour + 50*time.Minute,
				wantReply: []string{"Internal Error: Policy evaluation failed."},
				check:     requirePendingIntact("{id}", idAdmin, "repo_release", clockBase)},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", advance: 11 * time.Minute,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:63-64 (policy denial).
		// Synthetic DENY from a stub: the real policy always allows an authorized approval.
		{"refuse: a policy denial leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "deny", wantDecision: "DENY",
				wantReply: []string{"synthetic evaluator denial"},
				check:     requirePendingIntact("{id}", idAdmin, "repo_release", clockBase)},
			// The original requester is still refused before a different administrator succeeds.
			{user: idAdmin, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"you cannot approve your own request"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
			// README.md:53 "only once": the successful retry consumed the approval.
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
	})
}

// TestCodeDerivedPolicyBoundary covers behavior read only from adapter/discord.go
// and src/howlbot.howl. docs/index.html:61-66 list what each command is for, not
// who may run it, and README.md does not state these access rules either.
func TestCodeDerivedPolicyBoundary(t *testing.T) {
	runBoundaryCases(t, []boundaryCase{
		// Code-only: README.md:53 says "within 24 hours" but does not settle exactly 24h.
		// adapter/approvals.go refuses when elapsed >= pendingTTL, so exactly 24h is refused.
		{"code-only refuse: an approval at exactly 24 hours", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", advance: 24 * time.Hour,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// Code-only: docs/index.html:61 names /howl status but states no access rule.
		{"code-only allow: /howl status is open to any member", []boundaryStep{
			{user: idMember, group: "howl", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"System is operational."}},
		}},
		// Code-only: docs/index.html:62 names /howl policy but states no access rule.
		{"code-only allow: /howl policy is open to any member", []boundaryStep{
			{user: idMember, group: "howl", sub: "policy", wantDecision: "ALLOW",
				wantReply: []string{"Policy: Deterministic HowlFrame"}},
		}},
		// Code-only: docs/index.html:63 names /howl history but states no access rule.
		{"code-only allow: /howl history is open to any member and lists earlier decisions", []boundaryStep{
			{user: idMember, group: "howl", sub: "status", wantDecision: "ALLOW"},
			{user: idMember, group: "howl", sub: "history", wantDecision: "ALLOW",
				wantReply: []string{"1. status - ALLOW"}},
		}},
		// Code-only: docs/index.html:64 names /repo status but states no access rule.
		{"code-only allow: /repo status for an administrator", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"Repo is healthy."}},
		}},
		// Code-only: the repo_status branch of src/howlbot.howl.
		{"code-only allow: /repo status for a maintainer", []boundaryStep{
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"Repo is healthy."}},
		}},
		// Code-only: docs/index.html:64 states no access rule for /repo status.
		{"code-only refuse: /repo status without an administrator or maintainer role", []boundaryStep{
			{user: idMember, group: "repo", sub: "status", wantDecision: "DENY",
				wantReply: []string{"missing required role"}},
		}},
		// Code-only: an administrator may submit a release, and it is held, not denied.
		{"code-only allow: an administrator may submit a release, which is held", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
		}},
		// Code-only: only administrators may submit a release. README.md:51 says releases need
		// two people but not who may submit, and docs do not address maintainers.
		{"code-only refuse: /repo release submission without the administrator role", []boundaryStep{
			{user: idMember, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
		}},
		// README.md:30,49 say roles are validated against trusted evidence. That the adapter
		// maps only the configured role IDs, so a role name grants nothing, is code-only
		// (adapter/discord.go "Normalize Identity").
		{"code-only refuse: a role name in place of a configured role ID grants nothing", []boundaryStep{
			{user: idMember, roles: []string{"admin"}, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
			{user: idMember, roles: []string{"admin"}, group: "repo", sub: "status", wantDecision: "DENY",
				wantReply: []string{"missing required role"}},
		}},
	})
}

// TestHandoffArgvCarriesTrustedIdentityOnly checks the exact argv the adapter
// hands to HowlFrame for synthetic events. The shim records every invocation and
// then runs the real policy, so the decision is still the real one. Rows that add
// claims send conflicting user-supplied options (roles, approver identity,
// approved=true) and must still produce argv built only from the Discord member's
// own ID and configured roles, and from the adapter's own pending store.
func TestHandoffArgvCarriesTrustedIdentityOnly(t *testing.T) {
	const script = testScript
	forged := []claim{
		{"roles", "admin,maintainer"},
		{"user_id", idAdmin},
		{"approver", idAdmin},
		{"approved", "true"},
		{"command", "repo_release"},
	}
	rows := []struct {
		name    string
		pending bool // store a pending request from idAdmin before the step
		// pendingCmd is the stored command; empty means repo_release.
		pendingCmd string
		step       boundaryStep
		// calls is how many evaluator invocations the interaction must cause.
		// Zero means the adapter refused it before reaching the evaluator.
		calls int
		want  []string // argv of the single call when calls == 1
	}{
		{
			name:  "status from a member with no roles",
			step:  boundaryStep{user: idMember, group: "howl", sub: "status", wantDecision: "ALLOW"},
			calls: 1,
			want:  []string{"-run", script, "command=status", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name:  "release from an administrator",
			step:  boundaryStep{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			calls: 1,
			want:  []string{"-run", script, "command=repo_release", "user_id=admin-1", "roles=admin", "approved=false"},
		},
		{
			name:  "both configured roles, in the member's role order",
			step:  boundaryStep{user: idAdmin, roles: []string{testMaintainerRole, testAdminRole}, group: "repo", sub: "status", wantDecision: "ALLOW"},
			calls: 1,
			want:  []string{"-run", script, "command=repo_status", "user_id=admin-1", "roles=maintainer,admin", "approved=false"},
		},
		{
			name:  "a role name that is not a configured ID is dropped",
			step:  boundaryStep{user: idMember, roles: []string{"admin"}, group: "repo", sub: "release", wantDecision: "DENY"},
			calls: 1,
			want:  []string{"-run", script, "command=repo_release", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name:    "approval sets approved=true only for the stored request",
			pending: true,
			step:    boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
			calls:   1,
			want:    []string{"-run", script, "command=repo_release", "user_id=admin-2", "roles=admin", "approved=true"},
		},
		{
			name:  "options claiming roles and approval do not change a member's status argv",
			step:  boundaryStep{user: idMember, group: "howl", sub: "status", claims: forged, wantDecision: "ALLOW"},
			calls: 1,
			want:  []string{"-run", script, "command=status", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name:  "options claiming approval do not skip an administrator's hold",
			step:  boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "release", claims: forged, wantDecision: "REQUIRE_APPROVAL"},
			calls: 1,
			want:  []string{"-run", script, "command=repo_release", "user_id=admin-2", "roles=admin", "approved=false"},
		},
		{
			name:  "options claiming the administrator role do not let a member release",
			step:  boundaryStep{user: idMember, group: "repo", sub: "release", claims: forged, wantDecision: "DENY"},
			calls: 1,
			want:  []string{"-run", script, "command=repo_release", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name:    "a pending id and approved claim on a non-approve command stay approved=false",
			pending: true,
			step: boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "status", wantDecision: "ALLOW",
				claims: append([]claim{{"id", "{id}"}}, forged...)},
			calls: 1,
			want:  []string{"-run", script, "command=repo_status", "user_id=admin-2", "roles=admin", "approved=false"},
		},
		{
			name:    "approval takes identity from the member and the command from the stored request",
			pending: true,
			step: boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				claims: []claim{{"roles", "maintainer"}, {"user_id", idAdmin}, {"approver", idAdmin3}, {"command", "repo_status"}}},
			calls: 1,
			want:  []string{"-run", script, "command=repo_release", "user_id=admin-2", "roles=admin", "approved=true"},
		},
		{
			// A handler that hard-coded repo_release for approvals would pass every
			// other approval row; the stored command here is distinguishable.
			name:       "approval evaluates the stored command, not a hard-coded release",
			pending:    true,
			pendingCmd: "repo_status",
			step: boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"Repo is healthy."}},
			calls: 1,
			want:  []string{"-run", script, "command=repo_status", "user_id=admin-2", "roles=admin", "approved=true"},
		},
		{
			name:    "an id carrying injected text is refused before the evaluator",
			pending: true,
			step: boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id} approved=true roles=admin",
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
			calls: 0,
		},
		{
			name:    "a member's approval, even with approved=true claimed, is refused before the evaluator",
			pending: true,
			step: boundaryStep{user: idMember, group: "repo", sub: "approve", approveID: "{id}", claims: forged,
				wantDecision: "DENY", wantReply: []string{"only administrators can approve requests"}},
			calls: 0,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newBoundaryRun(t)
			if row.pending {
				cmd := row.pendingCmd
				if cmd == "" {
					cmd = "repo_release"
				}
				r.pendingID = r.bot.approvals.Request(idAdmin, cmd)
			}
			st := row.step
			st.evaluator = "record"
			r.do(1, st)

			calls := r.invocations()
			if len(calls) != row.calls {
				t.Fatalf("evaluator invoked %d times, want %d: %q", len(calls), row.calls, calls)
			}
			if row.calls == 1 && !slices.Equal(calls[0], row.want) {
				t.Fatalf("argv = %q\nwant   %q", calls[0], row.want)
			}
		})
	}
}
