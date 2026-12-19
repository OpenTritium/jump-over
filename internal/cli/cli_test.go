package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/alecthomas/kong"

	"github.com/OpenTritium/jump-over/internal/model"
)

// parseForTest parses args into a rootCmd, mirroring parseArgs but without
// os.Exit paths so tests can inspect the selected command values.
func parseForTest(t *testing.T, args []string) *rootCmd {
	t.Helper()
	var root rootCmd
	ctx, err := kongParse(&root, args)
	if err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	_ = ctx
	return &root
}

func TestRunCapturesArgvAfterSeparator(t *testing.T) {
	root := parseForTest(t, []string{"run", "s1", "--", "grep", "-v", "^match", "file name.txt"})
	if len(root.Run.Command) != 5 {
		t.Fatalf("argv after -- = %v, want 5 tokens (separator plus 4 tokens)", root.Run.Command)
	}
	if root.Run.Command[1] != "grep" || root.Run.Command[2] != "-v" || root.Run.Command[3] != "^match" || root.Run.Command[4] != "file name.txt" {
		t.Fatalf("run command = %v", root.Run.Command)
	}
}

func TestRunSingleTokenStaysVerbatim(t *testing.T) {
	root := parseForTest(t, []string{"run", "s1", "--", "docker exec -it box   sh"})
	if got := runCommandString(root.Run.Command); got != "docker exec -it box   sh" {
		t.Fatalf("single token = %q, want verbatim", got)
	}
}

func TestRunCommandStringPreservesQuoting(t *testing.T) {
	if s := runCommandString([]string{"bash", "-c", "echo 'a b' && ls"}); s != `'bash' '-c' 'echo '"'"'a b'"'"' && ls'` {
		t.Fatalf("multi-token quoting = %q", s)
	}
	if s := runCommandString(nil); s != "" {
		t.Fatalf("nil tokens = %q", s)
	}
}

func TestShellQuoteEmbedsQuotes(t *testing.T) {
	if s := shellQuote(`say "hi"`); s != `'say "hi"'` {
		t.Fatalf("shellQuote double quotes = %q", s)
	}
	if s := shellQuote("it's"); s != `'it'"'"'s'` {
		t.Fatalf("shellQuote single quote = %q", s)
	}
}

func TestExitStatusClassification(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{model.Errorf("AUTH_REQUIRED", "login first"), exitAuth},
		{model.Errorf("MFA_REQUIRED", "needs code"), exitAuth},
		{model.Errorf("SESSION_CLOSED", "gone"), exitContextReset},
		{model.Errorf("INVALID_ARGUMENT", "bad"), exitFailure},
		{failure("boom"), exitFailure},
		{operationFailure(errors.New("exited 3")), exitOperationFail},
		{nil, exitSuccess},
	}
	for _, tc := range cases {
		got, _ := classify(tc.err)
		if got != tc.want {
			t.Errorf("classify(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestApplyChallengeCyclesMFAAndCaptcha(t *testing.T) {
	req := &model.LoginRequest{}
	status := &model.AuthStatus{NeedsInput: "mfa", MFATypes: []string{"otp"}}
	applyChallenge(req, status, "123456")
	if req.MFACode != "123456" || req.Captcha != "" {
		t.Fatalf("mfa single type: %+v", req)
	}
	status = &model.AuthStatus{NeedsInput: "mfa", MFATypes: []string{"otp", "sms"}}
	req = &model.LoginRequest{}
	applyChallenge(req, status, "otp")
	if req.MFAType != "otp" || req.MFACode != "" {
		t.Fatalf("mfa type selection: %+v", req)
	}
	applyChallenge(req, status, "999999")
	if req.MFACode != "999999" {
		t.Fatalf("mfa code after selection: %+v", req)
	}
	status = &model.AuthStatus{NeedsInput: "captcha"}
	req = &model.LoginRequest{MFACode: "999999"}
	applyChallenge(req, status, "AB12")
	if req.Captcha != "AB12" || req.MFACode != "" {
		t.Fatalf("captcha switch: %+v", req)
	}
}

func TestEventFilterMatchesTypesAndOperations(t *testing.T) {
	f := eventFilter{types: setOf([]string{"operation.completed"}), operations: setOf([]string{"op1"})}
	if !f.matches(model.Event{Type: "operation.completed", OperationID: "op1"}) {
		t.Fatal("matching event filtered out")
	}
	if f.matches(model.Event{Type: "session.opened", OperationID: "op1"}) {
		t.Fatal("wrong type passed filter")
	}
	if f.matches(model.Event{Type: "operation.completed", OperationID: "op2"}) {
		t.Fatal("wrong operation passed filter")
	}
	broad := eventFilter{}
	if !broad.matches(model.Event{Type: "anything"}) {
		t.Fatal("empty filter must pass everything")
	}
}

func TestOperationTerminalDetection(t *testing.T) {
	if !(model.Event{Operation: &model.Operation{State: "completed"}}).OperationTerminal() {
		t.Fatal("completed payload not terminal")
	}
	if (model.Event{Operation: &model.Operation{State: "running"}}).OperationTerminal() {
		t.Fatal("running payload treated terminal")
	}
	if !(model.Event{Type: "operation.failed"}).OperationTerminal() {
		t.Fatal("failed type not terminal")
	}
	if (model.Event{Type: "operation.output"}).OperationTerminal() {
		t.Fatal("output type treated terminal")
	}
}

func TestNormalWatchEnd(t *testing.T) {
	if !normalWatchEnd(errWatchDone) {
		t.Fatal("errWatchDone must be a normal end")
	}
}

func TestAuthStatusTextMasksNothingSecret(t *testing.T) {
	s := &model.AuthStatus{Profile: "default", State: "needs_input", NeedsInput: "captcha", CaptchaPath: "/tmp/x.png"}
	out := authStatusText(s)
	if !contains(out, "captcha:     /tmp/x.png") {
		t.Fatalf("captcha path missing from human output: %q", out)
	}
	if contains(out, "password") || contains(out, "cookie") {
		t.Fatalf("human output must not mention secret material: %q", out)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}()
}

// kongParse parses args into the typed root, the same way parseArgs does.
func kongParse(root *rootCmd, args []string) (*kong.Context, error) {
	parser := kong.Must(root, kong.Name("jump"), kong.Exit(func(int) {}))
	return parser.Parse(args)
}

func TestFsRecursiveFlagParsing(t *testing.T) {
	list := parseForTest(t, []string{"fs", "ls", "s1", "/remote", "--recursive"})
	if !list.Fs.List.Recursive {
		t.Fatalf("fs ls flags parsed wrong: %+v", list.Fs.List)
	}
	get := parseForTest(t, []string{"fs", "get", "s1", "/remote", "/local", "--recursive"})
	if !get.Fs.Get.Recursive || get.Fs.Get.Overwrite {
		t.Fatalf("fs get flags parsed wrong: %+v", get.Fs.Get)
	}
	put := parseForTest(t, []string{"fs", "put", "s1", "/local", "/remote", "--recursive", "--overwrite"})
	if !put.Fs.Put.Recursive || !put.Fs.Put.Overwrite {
		t.Fatalf("fs put flags parsed wrong: %+v", put.Fs.Put)
	}
	move := parseForTest(t, []string{"fs", "mv", "s1", "/source", "/target", "--overwrite"})
	if !move.Fs.Move.Overwrite {
		t.Fatalf("fs mv flags parsed wrong: %+v", move.Fs.Move)
	}
	run := parseForTest(t, []string{"run", "s1", "--confirm-review", "--", "top"})
	if !run.Run.ConfirmReview {
		t.Fatalf("run confirm-review flag parsed wrong: %+v", run.Run)
	}
}

func TestAuthImportRemoved(t *testing.T) {
	var stdout, stderr bytes.Buffer
	status, err := Run(t.Context(), []string{"auth", "import", "/tmp/auth-state.json"}, &stdout, &stderr)
	if status != exitUsage || err == nil {
		t.Fatalf("auth import must be rejected: status=%d err=%v", status, err)
	}
}

func TestServerModesRejectMixedOptions(t *testing.T) {
	for _, args := range [][]string{
		{"mcp", "serve"},
		{"mcp", "serve", "--transport=stdio"},
		{"spawn", "--listen=127.0.0.1:18765"},
		{"spawn", "--token-file=private"},
		{"daemon", "--transport=stdio"},
	} {
		var stdout, stderr bytes.Buffer
		status, err := Run(t.Context(), args, &stdout, &stderr)
		if status != exitUsage || err == nil || stdout.Len() != 0 {
			t.Errorf("%v: status=%d err=%v stdout=%q", args, status, err, stdout.String())
		}
	}
}

func TestHelpSucceedsWithoutRequiredArguments(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"open", "--help"}, {"fs", "put", "--help"}, {"spawn", "--help"}, {"daemon", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			status, err := Run(t.Context(), args, &stdout, &stderr)
			if status != 0 || err != nil {
				t.Fatalf("help failed: status=%d error=%v stderr=%s", status, err, stderr.String())
			}
			if !strings.Contains(stdout.String(), "Usage:") || stderr.Len() != 0 {
				t.Fatalf("help used the wrong output stream: stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}
