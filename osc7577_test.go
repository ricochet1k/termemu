package termemu

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

const resumeTestTime = int64(1795543200)

type resumeSinkFrontend struct {
	*MockFrontend
	reports []ProgramResumeReport
}

func (f *resumeSinkFrontend) ProgramResume(v LockedView, report ProgramResumeReport) {
	if w, h := v.Size(); w <= 0 || h <= 0 {
		panic("ProgramResume got an unusable LockedView")
	}
	f.reports = append(f.reports, report)
}

func newResumeTestTerminal(t *testing.T, token string) (*terminal, *resumeSinkFrontend) {
	t.Helper()
	f := &resumeSinkFrontend{MockFrontend: NewMockFrontend()}
	b := NewNoPTYBackend(bytes.NewReader(nil), io.Discard)
	b.SetResumeToken(token)
	term := newTerminal(f, b, TextReadModeRune)
	term.resumeNow = func() time.Time { return time.Unix(resumeTestTime, 0) }
	return term, f
}

func feedOSC7577(t *testing.T, term *terminal, body string) {
	t.Helper()
	seq := "\x1b]7577;" + body + "\x1b\\"
	if err := term.testFeedTerminalInputFromBackend([]byte(seq), TextReadModeRune); err != nil {
		t.Fatalf("feeding OSC 7577: %v", err)
	}
}

func resumeMAC(body, token string) string {
	sum := sha256.Sum256([]byte(body + ":" + token))
	return hex.EncodeToString(sum[:])
}

func withResumeMAC(body, token string) string {
	return body + ":mac=" + resumeMAC(body, token)
}

func resumeB64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func TestOSC7577SpecExamples(t *testing.T) {
	const token = "dummy-token-replace-me"
	tests := []struct {
		name string
		body string
		want ProgramResumeReport
	}{
		{
			name: "neovim session",
			body: "pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt:mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b",
			want: ProgramResumeReport{
				PID:      74877,
				Time:     1795543200,
				Argv:     []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"},
				Accepted: true,
			},
		},
		{
			name: "clear",
			body: "pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93",
			want: ProgramResumeReport{
				PID:      74877,
				Time:     1795543200,
				Clear:    true,
				Accepted: true,
			},
		},
		{
			name: "lazygit with cwd",
			body: "pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==:mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1",
			want: ProgramResumeReport{
				PID:      74877,
				Time:     1795543200,
				Argv:     []string{"lazygit"},
				Cwd:      "/home/user/src/project",
				Accepted: true,
			},
		},
		{
			name: "wrapper",
			body: "pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94:mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65",
			want: ProgramResumeReport{
				PID:      90412,
				Time:     1795543200,
				Argv:     []string{"resume-wrap", "ssh", "devbox"},
				Accepted: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			term, f := newResumeTestTerminal(t, token)
			feedOSC7577(t, term, tt.body)
			if len(f.reports) != 1 {
				t.Fatalf("got %d reports, want 1", len(f.reports))
			}
			got := f.reports[0]
			if got.PID != tt.want.PID || got.Time != tt.want.Time ||
				got.Clear != tt.want.Clear || got.Cwd != tt.want.Cwd ||
				got.Accepted != tt.want.Accepted || got.Reason != tt.want.Reason ||
				strings.Join(got.Argv, "\x00") != strings.Join(tt.want.Argv, "\x00") {
				t.Fatalf("report = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestOSC7577IgnoresBadMACAndTime(t *testing.T) {
	const token = "dummy-token-replace-me"
	goodBody := "pid=74877:time=1795543200:argv=bnZpbQ=="
	tests := []struct {
		name string
		body string
	}{
		{name: "bad mac", body: "pid=74877:time=1795543200:argv=bnZpbQ==:mac=" + strings.Repeat("0", 64)},
		{name: "missing mac", body: goodBody},
		{name: "mac not last", body: "mac=" + resumeMAC("pid=74877:time=1795543200:argv=bnZpbQ==", token) + ":pid=74877:time=1795543200:argv=bnZpbQ=="},
		{name: "missing time", body: withResumeMAC("pid=74877:argv=bnZpbQ==", token)},
		{name: "invalid time", body: withResumeMAC("pid=74877:time=01:argv=bnZpbQ==", token)},
		{name: "time too old", body: withResumeMAC("pid=74877:time=1000000000:argv=bnZpbQ==", token)},
		{name: "feature query", body: "?"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			term, f := newResumeTestTerminal(t, token)
			feedOSC7577(t, term, tt.body)
			if len(f.reports) != 0 {
				t.Fatalf("ignored report produced %d callbacks", len(f.reports))
			}
		})
	}
}

func TestOSC7577RejectsInvalidBodies(t *testing.T) {
	const token = "dummy-token-replace-me"
	time := strconv.FormatInt(resumeTestTime, 10)
	base := func(extra string) string {
		return "pid=74877:time=" + time + extra
	}
	tests := []struct {
		name string
		body string
	}{
		{name: "relative program", body: base(":argv=" + resumeB64("./run.sh"))},
		{name: "option-like program", body: base(":argv=" + resumeB64("-rf"))},
		{name: "relative cwd", body: base(":argv=" + resumeB64("nvim") + ":cwd=" + resumeB64("project"))},
		{name: "argv and clear", body: base(":argv=" + resumeB64("nvim") + ":clear=1")},
		{name: "neither argv nor clear", body: base("")},
		{name: "bad clear value", body: base(":clear=0")},
		{name: "unsupported need", body: base(":argv=" + resumeB64("nvim") + ":need=later")},
		{name: "missing pid", body: "time=" + time + ":argv=" + resumeB64("nvim")},
		{name: "duplicate key", body: base(":argv=" + resumeB64("nvim") + ":pid=74877")},
		{name: "empty first argv", body: base(":argv=," + resumeB64("x"))},
		{name: "control character", body: base(":argv=" + resumeB64("a\nb"))},
		{name: "invalid utf8", body: base(":argv=" + base64.StdEncoding.EncodeToString([]byte{0xff}))},
		{name: "bad base64", body: base(":argv=%%%")},
		{name: "empty need item", body: base(":argv=" + resumeB64("nvim") + ":need=")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			term, f := newResumeTestTerminal(t, token)
			feedOSC7577(t, term, withResumeMAC(tt.body, token))
			if len(f.reports) != 1 {
				t.Fatalf("got %d reports, want 1 rejection", len(f.reports))
			}
			if got := f.reports[0]; got.Accepted || got.Reason == "" {
				t.Fatalf("report = %#v, want a rejection with a reason", got)
			}
		})
	}
}

func TestOSC7577AcceptsExtensionsAndEmptyArguments(t *testing.T) {
	const token = "dummy-token-replace-me"
	term, f := newResumeTestTerminal(t, token)
	body := "pid=1:time=" + strconv.FormatInt(resumeTestTime, 10) +
		":argv=" + resumeB64("tool") + "," + resumeB64("") + "," + resumeB64("-x") +
		":cwd=" + resumeB64("/tmp") +
		":need=argv,cwd" +
		":future=value"
	feedOSC7577(t, term, withResumeMAC(body, token))
	if len(f.reports) != 1 || !f.reports[0].Accepted {
		t.Fatalf("reports = %#v, want one accepted report", f.reports)
	}
	got := f.reports[0]
	if strings.Join(got.Argv, "|") != "tool||-x" {
		t.Fatalf("argv = %q, want tool||-x", got.Argv)
	}
	if got.Cwd != "/tmp" {
		t.Fatalf("cwd = %q, want /tmp", got.Cwd)
	}
}

func TestOSC7577IgnoresReplayedEarlierReport(t *testing.T) {
	const token = "dummy-token-replace-me"
	term, f := newResumeTestTerminal(t, token)
	timeStr := strconv.FormatInt(resumeTestTime, 10)

	first := "pid=9:time=" + timeStr + ":argv=" + resumeB64("first")
	feedOSC7577(t, term, withResumeMAC(first, token))

	// Same owner, earlier but still inside the time window: ignored.
	earlier := "pid=9:time=" + strconv.FormatInt(resumeTestTime-10, 10) + ":argv=" + resumeB64("earlier")
	feedOSC7577(t, term, withResumeMAC(earlier, token))

	// Later report for the same owner replaces it.
	later := "pid=9:time=" + strconv.FormatInt(resumeTestTime+1, 10) + ":argv=" + resumeB64("later")
	feedOSC7577(t, term, withResumeMAC(later, token))

	if len(f.reports) != 2 {
		t.Fatalf("got %d reports, want 2", len(f.reports))
	}
	if strings.Join(f.reports[0].Argv, " ") != "first" || strings.Join(f.reports[1].Argv, " ") != "later" {
		t.Fatalf("reports = %#v, want first then later", f.reports)
	}
}

func TestOSC7577RequiresBackendToken(t *testing.T) {
	f := &resumeSinkFrontend{MockFrontend: NewMockFrontend()}
	b := NewNoPTYBackend(bytes.NewReader(nil), io.Discard)
	b.SetResumeToken("")
	// Force an empty token: SetResumeToken("") makes ResumeToken mint a new
	// one, so use a backend that cannot provide OSC 7577 at all instead.
	term := newTerminal(f, &noResumeTokenBackend{Backend: b}, TextReadModeRune)
	term.resumeNow = func() time.Time { return time.Unix(resumeTestTime, 0) }

	body := withResumeMAC("pid=1:time="+strconv.FormatInt(resumeTestTime, 10)+":clear=1", "any")
	if err := term.testFeedTerminalInputFromBackend([]byte("\x1b]7577;"+body+"\x1b\\"), TextReadModeRune); err != nil {
		t.Fatalf("feeding OSC 7577: %v", err)
	}
	if len(f.reports) != 0 {
		t.Fatalf("unauthenticated report produced %d callbacks", len(f.reports))
	}
}

type noResumeTokenBackend struct {
	Backend
}

func TestResumeTokenShapeAndUniqueness(t *testing.T) {
	a := &PTYBackend{}
	b := &PTYBackend{}
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()

	for _, tok := range []string{a.ResumeToken(), a.ResumeToken(), b.ResumeToken()} {
		if len(tok) < 22 || len(tok) > 64 {
			t.Fatalf("token length = %d, want 22..64", len(tok))
		}
		for _, c := range tok {
			if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-", c) {
				t.Fatalf("token %q contains invalid character %q", tok, c)
			}
		}
	}
	if a.ResumeToken() != a.ResumeToken() {
		t.Fatal("ResumeToken is not stable within one backend")
	}
	if a.ResumeToken() == b.ResumeToken() {
		t.Fatal("two backends share a token")
	}
}

func TestOSC7577IgnoresUppercaseMAC(t *testing.T) {
	const token = "dummy-token-replace-me"
	term, f := newResumeTestTerminal(t, token)
	body := "pid=1:time=" + strconv.FormatInt(resumeTestTime, 10) + ":clear=1"
	mac := strings.ToUpper(resumeMAC(body, token))
	feedOSC7577(t, term, body+":mac="+mac)
	if len(f.reports) != 0 {
		t.Fatalf("uppercase mac produced %d callbacks", len(f.reports))
	}
}

func TestHandoffCarriesResumeToken(t *testing.T) {
	const token = "handoff-token-1234567890"
	term, _ := newResumeTestTerminal(t, token)
	body := "pid=7:time=" + strconv.FormatInt(resumeTestTime, 10) + ":clear=1"
	feedOSC7577(t, term, withResumeMAC(body, token))
	if got := term.resumeLastTime[7]; got != resumeTestTime {
		t.Fatalf("last accepted time = %d, want %d", got, resumeTestTime)
	}

	h, err := term.captureHandoff(ReaderState{})
	if err != nil {
		t.Fatalf("captureHandoff: %v", err)
	}
	if h.ResumeToken != token {
		t.Fatalf("Handoff.ResumeToken = %q, want %q", h.ResumeToken, token)
	}
	if h.ResumeLastTime[7] != resumeTestTime {
		t.Fatalf("Handoff.ResumeLastTime = %#v, want pid 7 at %d", h.ResumeLastTime, resumeTestTime)
	}

	backend := NewNoPTYBackend(bytes.NewReader(nil), io.Discard)
	restored, err := NewFromHandoff(nil, backend, h)
	if err != nil {
		t.Fatalf("NewFromHandoff: %v", err)
	}
	defer func() { _ = restored.Close() }()
	if got := backend.ResumeToken(); got != token {
		t.Fatalf("restored backend token = %q, want %q", got, token)
	}
	rt, ok := restored.(*terminal)
	if !ok {
		t.Fatalf("restored terminal type = %T", restored)
	}
	if rt.resumeLastTime[7] != resumeTestTime {
		t.Fatalf("restored last time = %#v, want pid 7 at %d", rt.resumeLastTime, resumeTestTime)
	}
}
