package adapter

// Offline policy-boundary tests. Each case drives the real Bot.onInteractionCreate
// handler with a synthetic discordgo interaction, the same handoff the live
// adapter uses. Replies to Discord are captured by an in-process HTTP transport,
// so no Discord session connects, no token is used, and no network is touched.
//
// Decisions come from the real src/howlbot.howl run by howlframe, except where a
// case names a stub evaluator: the stubs exist only to exercise the adapter's
// documented handling of a failed, malformed or denied evaluation, which the
// authorized approval path cannot otherwise reach (the policy always allows it).

import (
	"encoding/json"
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
	decisionLine   = regexp.MustCompile(`\*\*Decision:\*\* (\w+)`)
)

// offlineSession records the replies the adapter sends to Discord. It answers
// interaction callbacks locally and refuses anything else.
type offlineSession struct {
	mu      sync.Mutex
	replies []string
}

func (o *offlineSession) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/callback") {
		return nil, fmt.Errorf("offline test refused non-callback request %s", req.URL.Path)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var body struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.replies = append(o.replies, body.Data.Content)
	o.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func (o *offlineSession) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.replies)
}

func (o *offlineSession) since(n int) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.replies[n:]...)
}

// boundaryStep is one synthetic slash command from one Discord member.
type boundaryStep struct {
	user      string   // Discord user ID of the invoking member
	roles     []string // Discord role IDs on the member, as the adapter receives them
	group     string   // "howl" or "repo"
	sub       string   // subcommand name
	approveID string   // /repo approve id; "{id}" means the id from the last reply
	evaluator string   // see boundaryRun.evaluator
	restart   bool     // forget all pending requests before this step
	advance   time.Duration
	// wantDecision, when set, must equal the reply's **Decision:** value.
	wantDecision string
	// wantReply substrings that must appear in the reply.
	wantReply []string
}

// boundaryRun holds the state of one case: one bot (so history persists across
// steps), an in-memory pending store, and a clock the case can advance.
type boundaryRun struct {
	t      *testing.T
	bot    *Bot
	s      *discordgo.Session
	off    *offlineSession
	clock  *time.Duration
	dir    string
	lastID string
}

func newBoundaryRun(t *testing.T) *boundaryRun {
	t.Helper()
	// The token is a synthetic placeholder. discordgo.New does not connect.
	s, err := discordgo.New("Bot offline-synthetic")
	if err != nil {
		t.Fatal(err)
	}
	off := &offlineSession{}
	s.Client = &http.Client{Transport: off}
	r := &boundaryRun{
		t:     t,
		s:     s,
		off:   off,
		clock: new(time.Duration),
		dir:   t.TempDir(),
		bot: &Bot{cfg: Config{
			AdminRoleID:      testAdminRole,
			MaintainerRoleID: testMaintainerRole,
			HowlbotScript:    testScript,
		}},
	}
	r.newStore()
	return r
}

// newStore models a fresh process: the in-memory pending store starts empty.
func (r *boundaryRun) newStore() {
	clock := r.clock
	a := NewApprovals()
	a.now = func() time.Time { return time.Now().Add(*clock) }
	r.bot.approvals = a
}

// evaluator returns the command the handler will exec as HowlframeCmd.
//
//	""          the real howlframe on PATH, running src/howlbot.howl
//	"missing"   a binary that does not exist (evaluator failure)
//	"malformed" a stub that prints a non-JSON result
//	"deny"      a stub that returns a synthetic DENY
//	"record"    the real howlframe behind a shim that logs the argv it was given
func (r *boundaryRun) evaluator(kind string) string {
	r.t.Helper()
	if kind == "missing" {
		return filepath.Join(r.dir, "no-such-evaluator")
	}
	real, err := exec.LookPath("howlframe")
	if err != nil {
		r.t.Skip("howlframe not in PATH; skipping policy-backed case")
	}
	if kind == "" {
		return real
	}
	if runtime.GOOS == "windows" {
		r.t.Skip("stub evaluators require POSIX shell")
	}
	var body string
	switch kind {
	case "malformed":
		body = `printf '%s\n' 'not a policy decision'` + "\n"
	case "deny":
		body = `printf '%s\n' '{"decision":"DENY","reason":"synthetic evaluator denial","action":"none","action_target":""}'` + "\n"
	case "record":
		log := filepath.Join(r.dir, "argv.log")
		body = fmt.Sprintf("printf '%%s\\n' ---- >> %s\nfor a in \"$@\"; do printf '%%s\\n' \"$a\" >> %s; done\nexec %s \"$@\"\n", log, log, real)
	default:
		r.t.Fatalf("unknown evaluator kind %q", kind)
	}
	script := filepath.Join(r.dir, "evaluator-"+kind)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		r.t.Fatal(err)
	}
	return script
}

// do sends one synthetic interaction through the real handler and checks the
// reply Discord would have received.
func (r *boundaryRun) do(n int, st boundaryStep) string {
	t := r.t
	t.Helper()
	if st.restart {
		r.newStore()
	}
	*r.clock += st.advance
	r.bot.cfg.HowlframeCmd = r.evaluator(st.evaluator)

	id := st.approveID
	if id == "{id}" {
		id = r.lastID
	}
	sub := &discordgo.ApplicationCommandInteractionDataOption{Name: st.sub}
	if st.sub == "approve" {
		sub.Options = []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "id", Type: discordgo.ApplicationCommandOptionString, Value: id},
		}
	}
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:     "synthetic-interaction",
		Token:  "synthetic-token",
		Type:   discordgo.InteractionApplicationCommand,
		Member: &discordgo.Member{User: &discordgo.User{ID: st.user}, Roles: st.roles},
		Data: discordgo.ApplicationCommandInteractionData{
			Name:    st.group,
			Options: []*discordgo.ApplicationCommandInteractionDataOption{sub},
		},
	}}

	before := r.off.count()
	r.bot.onInteractionCreate(r.s, i)
	replies := r.off.since(before)
	if len(replies) != 1 {
		t.Fatalf("step %d: want exactly one reply to Discord, got %d", n, len(replies))
	}
	reply := replies[0]
	if m := approveHint.FindStringSubmatch(reply); m != nil {
		r.lastID = m[1]
	}
	if st.wantDecision == "REQUIRE_APPROVAL" && r.lastID == "" {
		t.Fatalf("step %d: REQUIRE_APPROVAL reply carried no approval id:\n%s", n, reply)
	}
	if st.wantDecision != "" {
		m := decisionLine.FindStringSubmatch(reply)
		if m == nil || m[1] != st.wantDecision {
			t.Fatalf("step %d: decision = %v, want %s; reply:\n%s", n, m, st.wantDecision, reply)
		}
	}
	for _, want := range st.wantReply {
		if !strings.Contains(reply, want) {
			t.Fatalf("step %d: reply missing %q; reply:\n%s", n, want, reply)
		}
	}
	return reply
}

func TestDocumentedPolicyBoundary(t *testing.T) {
	cases := []struct {
		name  string
		steps []boundaryStep
	}{
		// ---- Documented allow ----

		// docs/index.html:61 "/howl status - System check"
		{"allow: /howl status is read-only and open to any member", []boundaryStep{
			{user: idMember, group: "howl", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"System is operational."}},
		}},
		// docs/index.html:62 "/howl policy - Show current policy constraints"
		{"allow: /howl policy shows the policy", []boundaryStep{
			{user: idMember, group: "howl", sub: "policy", wantDecision: "ALLOW",
				wantReply: []string{"Policy: Deterministic HowlFrame"}},
		}},
		// docs/index.html:63 "/howl history - View audit trail"
		{"allow: /howl history lists earlier decisions", []boundaryStep{
			{user: idMember, group: "howl", sub: "status", wantDecision: "ALLOW"},
			{user: idMember, group: "howl", sub: "history", wantDecision: "ALLOW",
				wantReply: []string{"1. status - ALLOW"}},
		}},
		// docs/index.html:64 "/repo status - Repository status"
		// README.md:30,49 authorization uses roles validated by the adapter
		{"allow: /repo status for an administrator", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"Repo is healthy."}},
		}},
		// Code-only: docs name the command but do not say which roles pass.
		// Reflects the repo_status branch of src/howlbot.howl.
		{"allow: /repo status for a maintainer", []boundaryStep{
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "status", wantDecision: "ALLOW",
				wantReply: []string{"Repo is healthy."}},
		}},
		// docs/index.html:65 "/repo release - Propose release (requires approval)"
		// README.md:51-52 REQUIRE_APPROVAL stores a pending request and replies with its id.
		// The approved flag is never user input, so an admin cannot skip the hold.
		{"allow: an administrator's release is held for approval, not executed", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL",
				wantReply: []string{"Another administrator must approve this request: `/repo approve "}},
		}},
		// README.md:52-54 approval by a different administrator executes the stored request.
		// docs/index.html:66 "/repo approve <id> - Approve operation"
		{"allow: a different administrator's approval executes the stored release", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
		}},

		// ---- Documented refusal ----

		// README.md:49,51 "No user input can force a branch" and "Releases need two people".
		// Non-admin DENY wording ("only admins can release") is code-only.
		// The maintainer case is code-only as well: docs do not address maintainers.
		{"refuse: /repo release without the administrator role", []boundaryStep{
			{user: idMember, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
		}},
		// README.md:30 "captures ... validated roles"; README.md:49 "validated against trusted evidence".
		// The adapter maps only configured role IDs, so a role name grants nothing.
		{"refuse: a role name in place of a configured role ID grants nothing", []boundaryStep{
			{user: idMember, roles: []string{"admin"}, group: "repo", sub: "release", wantDecision: "DENY",
				wantReply: []string{"only admins can release"}},
			{user: idMember, roles: []string{"admin"}, group: "repo", sub: "status", wantDecision: "DENY",
				wantReply: []string{"missing required role"}},
		}},
		// Code-only: docs do not say which roles may run /repo status.
		{"refuse: /repo status without an administrator or maintainer role", []boundaryStep{
			{user: idMember, group: "repo", sub: "status", wantDecision: "DENY",
				wantReply: []string{"missing required role"}},
		}},
		// README.md:61-62 "approvers must currently hold the configured administrator role".
		// README.md:63-64 a refused approval leaves the request for an authorized approver.
		{"refuse: a maintainer or member cannot approve, and the request survives", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idMaintainer, roles: maintainerRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"only administrators can approve requests"}},
			{user: idMember, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"only administrators can approve requests"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW",
				wantReply: []string{"**Action executed:** Release executed."}},
		}},
		// README.md:53-54 "only when the approver is not the requester".
		{"refuse: a requester cannot approve their own request", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"you cannot approve your own request"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:53-54 "anything else is denied" (unknown id).
		{"refuse: an unknown approval id", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "deadbeef", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// docs/index.html:66 "/repo approve <id>" requires the id.
		{"refuse: /repo approve without an id", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "", wantDecision: "DENY",
				wantReply: []string{"give the request id"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:53 "only once": a consumed approval cannot be used again.
		{"refuse: an approval is consumed once", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
			{user: idAdmin3, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "DENY",
				wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:53 "within 24 hours"; README.md:64 "until its 24-hour expiry".
		{"refuse: an approval after the 24-hour window", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", advance: 24*time.Hour + time.Minute,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:54-55 "a restart forgets them and they must be requested again".
		{"refuse: a restart forgets pending requests", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", restart: true,
				wantDecision: "DENY", wantReply: []string{"no pending request with that id"}},
		}},
		// README.md:63-64 "a failed evaluator preserves the original request for retry".
		{"refuse: a failed evaluator leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "missing",
				wantReply: []string{"Internal Error: Policy evaluation failed."}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:63-64 "a ... malformed result ... preserves the original request for retry".
		{"refuse: a malformed evaluator result leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "malformed",
				wantReply: []string{"Internal Error: Invalid policy decision format."}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
		// README.md:63-64 "a policy denial ... preserves the original request for retry".
		// Synthetic DENY from a stub: the real policy always allows an authorized approval.
		{"refuse: a policy denial leaves the request retriable", []boundaryStep{
			{user: idAdmin, roles: adminRole, group: "repo", sub: "release", wantDecision: "REQUIRE_APPROVAL"},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", evaluator: "deny", wantDecision: "DENY",
				wantReply: []string{"synthetic evaluator denial"}},
			{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}", wantDecision: "ALLOW"},
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newBoundaryRun(t)
			for n, st := range c.steps {
				r.do(n+1, st)
			}
		})
	}
}

// TestHandoffArgvCarriesTrustedIdentityOnly checks the exact argv the adapter
// hands to HowlFrame for synthetic events. The shim records the argv and then
// runs the real policy, so the decision is still the real one.
func TestHandoffArgvCarriesTrustedIdentityOnly(t *testing.T) {
	const script = testScript
	rows := []struct {
		name    string
		pending bool // store a pending release from idAdmin before the step
		step    boundaryStep
		want    []string
	}{
		{
			name: "status from a member with no roles",
			step: boundaryStep{user: idMember, group: "howl", sub: "status"},
			want: []string{"-run", script, "command=status", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name: "release from an administrator",
			step: boundaryStep{user: idAdmin, roles: adminRole, group: "repo", sub: "release"},
			want: []string{"-run", script, "command=repo_release", "user_id=admin-1", "roles=admin", "approved=false"},
		},
		{
			name: "both configured roles, in the member's role order",
			step: boundaryStep{user: idAdmin, roles: []string{testMaintainerRole, testAdminRole}, group: "repo", sub: "status"},
			want: []string{"-run", script, "command=repo_status", "user_id=admin-1", "roles=maintainer,admin", "approved=false"},
		},
		{
			name: "a role name that is not a configured ID is dropped",
			step: boundaryStep{user: idMember, roles: []string{"admin"}, group: "repo", sub: "release"},
			want: []string{"-run", script, "command=repo_release", "user_id=member-1", "roles=", "approved=false"},
		},
		{
			name:    "approval sets approved=true only for the stored request",
			pending: true,
			step:    boundaryStep{user: idAdmin2, roles: adminRole, group: "repo", sub: "approve", approveID: "{id}"},
			want:    []string{"-run", script, "command=repo_release", "user_id=admin-2", "roles=admin", "approved=true"},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newBoundaryRun(t)
			if row.pending {
				r.lastID = r.bot.approvals.Request(idAdmin, "repo_release")
			}
			st := row.step
			st.evaluator = "record"
			r.do(1, st)

			data, err := os.ReadFile(filepath.Join(r.dir, "argv.log"))
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(string(data), "----\n")
			got := strings.Split(strings.TrimSuffix(calls[len(calls)-1], "\n"), "\n")
			if !slices.Equal(got, row.want) {
				t.Fatalf("argv = %q\nwant   %q", got, row.want)
			}
		})
	}
}
