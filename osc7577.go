package termemu

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// OSC 7577 is the Program Resume Protocol: a program reports the command that
// can bring it back after the terminal restarts, authenticated with a token
// the terminal places in the initial process environment.
// https://www.superlogical.com/rex/docs/build/program-resume
//
// termemu parses and verifies reports and forwards them to an optional
// ProgramResumeSink. It deliberately does not store records, persist them, or
// run resume commands: those are host-application decisions and carry the
// trust model. The only terminal-side state is the last accepted report time
// per pid, which the protocol uses to ignore replayed reports.

const (
	// resumeTokenEnv is the feature-detection variable programs read.
	resumeTokenEnv = "OSC7577_TOKEN"
	// resumeTokenBytes is 32 bytes, rendered as 43 base64url characters
	// (within the protocol's 22-64 character range).
	resumeTokenBytes = 32
	// resumeTimeWindow is how far a report's timestamp may differ from the
	// terminal's clock. The protocol recommends 60 seconds.
	resumeTimeWindow = 60 * time.Second
)

// ProgramResumeReport is a verified OSC 7577 report.
//
// Accepted is false when the mac and time were valid but the report was
// rejected for its contents. The protocol requires a rejected report to
// remove the owner's stored records, so a sink should drop whatever it holds
// for PID (a rejected report with an unusable pid has PID 0 and no owner).
// Reports that fail the mac or time checks are ignored entirely and never
// produce a callback.
type ProgramResumeReport struct {
	PID   int
	Time  int64
	Argv  []string // resume command; nil for a clear report
	Cwd   string   // working directory, empty when absent
	Clear bool     // remove the matching record instead of creating one
	Need  []string // keys the terminal must implement, empty when absent

	Accepted bool
	Reason   string // why the report was rejected; empty when accepted
}

// ProgramResumeSink is an optional Frontend extension for OSC 7577 program
// resume reports. It is called with the terminal lock held and receives a
// LockedView: read state through the view and do not call locking terminal
// methods from ProgramResume.
//
// The sink owns record storage, persistence, trust policy, and actually
// restarting programs; termemu only verifies the report.
type ProgramResumeSink interface {
	ProgramResume(v LockedView, report ProgramResumeReport)
}

// newResumeToken returns a fresh OSC 7577 token, or "" if the system random
// source failed. An empty token leaves the feature unsupported rather than
// authenticating reports with a guessable secret.
func newResumeToken() string {
	var b [resumeTokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// backendResumeToken returns the token the backend injects into programs, or
// "" when the backend cannot authenticate reports.
func (t *terminal) backendResumeToken() string {
	if t.backend == nil {
		return ""
	}
	if p, ok := t.backend.(interface{ ResumeToken() string }); ok {
		return p.ResumeToken()
	}
	return ""
}

func (t *terminal) resumeNowTime() time.Time {
	if t.resumeNow != nil {
		return t.resumeNow()
	}
	return time.Now()
}

// handleOSC7577 verifies and dispatches one OSC 7577 program-resume report.
// The body is everything after "OSC 7577;".
func (t *terminal) handleOSC7577(body []byte) {
	// A body of "?" is reserved for a future query.
	if bytes.Equal(body, []byte("?")) {
		return
	}
	token := t.backendResumeToken()
	if token == "" {
		// Without a token no report can be authenticated, so ignore them all.
		return
	}

	report, deliver, accepted := t.parseProgramResume(body, token, t.resumeNowTime())
	if !deliver {
		return
	}
	if accepted {
		if t.resumeLastTime == nil {
			t.resumeLastTime = make(map[int]int64)
		}
		t.resumeLastTime[report.PID] = report.Time
	}
	if sink, ok := t.frontend.(ProgramResumeSink); ok {
		sink.ProgramResume(LockedView{t: t}, report)
	}
}

// parseProgramResume returns the decoded report, whether a sink should see it,
// and whether it was accepted. Ignored reports (bad mac or time) are not
// delivered; rejected reports are delivered with Accepted == false.
func (t *terminal) parseProgramResume(body []byte, token string, now time.Time) (ProgramResumeReport, bool, bool) {
	// The mac is verified over the raw bytes before anything is decoded.
	// It must be the final pair.
	macStart := bytes.LastIndex(body, []byte(":mac="))
	if macStart <= 0 {
		return ProgramResumeReport{}, false, false
	}
	macHex := body[macStart+len(":mac="):]
	if len(macHex) != sha256.Size*2 || !isLowerHex(macHex) {
		return ProgramResumeReport{}, false, false
	}
	mac, err := hex.DecodeString(string(macHex))
	if err != nil {
		return ProgramResumeReport{}, false, false
	}
	h := sha256.New()
	_, _ = h.Write(body[:macStart])
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(token))
	if subtle.ConstantTimeCompare(h.Sum(nil), mac) != 1 {
		return ProgramResumeReport{}, false, false
	}

	pairs, perr := parseResumePairs(body[:macStart])

	// The time check comes next. A report without a usable time is ignored,
	// not rejected, because there is nothing to validate it against.
	timeStr, hasTime := resumePairValue(pairs, "time")
	if !hasTime {
		return ProgramResumeReport{}, false, false
	}
	reportTime, ok := parseResumePositive(timeStr)
	if !ok {
		return ProgramResumeReport{}, false, false
	}
	nowUnix := now.Unix()
	window := int64(resumeTimeWindow / time.Second)
	if reportTime < nowUnix-window || reportTime > nowUnix+window {
		return ProgramResumeReport{}, false, false
	}
	report := ProgramResumeReport{Time: reportTime}

	// A pid is needed for the per-owner replay check, but pid validity is
	// validated below with the rest of the body.
	if pidStr, ok := resumePairValue(pairs, "pid"); ok {
		if pid, ok := parseResumePositive(pidStr); ok && pid <= maxIntValue() {
			report.PID = int(pid)
		}
	}
	if report.PID != 0 && t.resumeLastTime != nil {
		if last, ok := t.resumeLastTime[report.PID]; ok && reportTime < last {
			return ProgramResumeReport{}, false, false
		}
	}

	if perr != nil {
		report.Accepted = false
		report.Reason = "malformed body"
		return report, true, false
	}
	if _, ok := resumePairValue(pairs, "mac"); ok {
		report.Accepted = false
		report.Reason = "mac is not the last key"
		return report, true, false
	}

	report.Accepted = true
	if reason := validateResumeReport(&report, pairs); reason != "" {
		report.Accepted = false
		report.Reason = reason
		report.Argv = nil
		report.Cwd = ""
		report.Clear = false
		report.Need = nil
	}
	return report, true, report.Accepted
}

type resumePair struct {
	key   string
	value string
}

// parseResumePairs parses the key=value pairs before the mac. Values cannot
// contain ':' or ';', so splitting on ':' is exact.
func parseResumePairs(body []byte) ([]resumePair, error) {
	var pairs []resumePair
	seen := make(map[string]struct{})
	for _, part := range bytes.Split(body, []byte(":")) {
		if len(part) == 0 {
			return pairs, errMalformedResumeReport
		}
		eq := bytes.IndexByte(part, '=')
		if eq <= 0 {
			return pairs, errMalformedResumeReport
		}
		key := string(part[:eq])
		value := string(part[eq+1:])
		if !isResumeKeyName(key) {
			return pairs, errMalformedResumeReport
		}
		for i := 0; i < len(value); i++ {
			if !isResumeValueByte(value[i]) {
				return pairs, errMalformedResumeReport
			}
		}
		if _, ok := seen[key]; ok {
			return pairs, errMalformedResumeReport
		}
		seen[key] = struct{}{}
		pairs = append(pairs, resumePair{key: key, value: value})
	}
	return pairs, nil
}

var errMalformedResumeReport = &resumeReportError{"malformed OSC 7577 report"}

type resumeReportError struct{ s string }

func (e *resumeReportError) Error() string { return e.s }

func resumePairValue(pairs []resumePair, key string) (string, bool) {
	for _, p := range pairs {
		if p.key == key {
			return p.value, true
		}
	}
	return "", false
}

func isLowerHex(s []byte) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isResumeKeyName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func isResumeValueByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	case b == '_', b == '.', b == ',', b == '+', b == '/', b == '=', b == '-':
		return true
	}
	return false
}

// resumeKeyImplemented reports whether this terminal implements a key named
// by need. Every key defined by the specification is implemented here even
// though records are owned by the host.
func resumeKeyImplemented(key string) bool {
	switch key {
	case "pid", "time", "mac", "argv", "cwd", "clear", "need":
		return true
	}
	return false
}

// parseResumePositive parses the protocol's [1-9][0-9]* number form.
func parseResumePositive(s string) (int64, bool) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func maxIntValue() int64 {
	return int64(^uint(0) >> 1)
}

func validateResumeReport(report *ProgramResumeReport, pairs []resumePair) string {
	pidStr, ok := resumePairValue(pairs, "pid")
	if !ok {
		return "missing pid"
	}
	pid, ok := parseResumePositive(pidStr)
	if !ok || pid > maxIntValue() {
		return "invalid pid"
	}
	report.PID = int(pid)

	if needStr, ok := resumePairValue(pairs, "need"); ok {
		keys := strings.Split(needStr, ",")
		for _, key := range keys {
			if !isResumeKeyName(key) {
				return "invalid need"
			}
			if !resumeKeyImplemented(key) {
				return "unsupported need key " + key
			}
		}
		report.Need = keys
	}

	argvStr, hasArgv := resumePairValue(pairs, "argv")
	clearStr, hasClear := resumePairValue(pairs, "clear")
	if hasArgv == hasClear {
		return "exactly one of argv and clear is required"
	}
	if hasClear {
		if clearStr != "1" {
			return "invalid clear"
		}
		report.Clear = true
	} else {
		argv, err := decodeResumeArgv(argvStr)
		if err != nil {
			return "invalid argv"
		}
		if !validResumeProgram(argv[0]) {
			return "invalid program in argv"
		}
		report.Argv = argv
	}

	if cwdStr, ok := resumePairValue(pairs, "cwd"); ok {
		cwd, err := decodeResumeText(cwdStr)
		if err != nil {
			return "invalid cwd"
		}
		if !strings.HasPrefix(cwd, "/") {
			return "cwd is not absolute"
		}
		report.Cwd = cwd
	}
	return ""
}

func validResumeProgram(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") {
		return true
	}
	// A bare command name may not look like an option or contain a relative
	// path component.
	if strings.HasPrefix(s, "-") || strings.Contains(s, "/") {
		return false
	}
	return true
}

// decodeResumeArgv decodes the comma-separated base64 elements. Empty
// elements are empty arguments; the first element is checked by the caller.
func decodeResumeArgv(s string) ([]string, error) {
	parts := strings.Split(s, ",")
	argv := make([]string, len(parts))
	for i, part := range parts {
		text, err := decodeResumeText(part)
		if err != nil {
			return nil, err
		}
		argv[i] = text
	}
	return argv, nil
}

// decodeResumeText decodes one base64 value and enforces the protocol's UTF-8
// and control-character restrictions. Padding is optional but must be correct
// when present.
func decodeResumeText(s string) (string, error) {
	var (
		b   []byte
		err error
	)
	if strings.Contains(s, "=") {
		b, err = base64.StdEncoding.DecodeString(s)
	} else {
		b, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", errMalformedResumeReport
	}
	for _, r := range string(b) {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", errMalformedResumeReport
		}
	}
	return string(b), nil
}

func cloneResumeLastTime(m map[int]int64) map[int]int64 {
	if len(m) == 0 {
		return nil
	}
	out := make(map[int]int64, len(m))
	for pid, t := range m {
		out[pid] = t
	}
	return out
}
