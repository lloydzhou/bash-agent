package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ─── 配置测试 ───

func TestDefaultConfigThinkingEnvironment(t *testing.T) {
	t.Setenv("THINKING", "enabled")
	t.Setenv("EFFORT", "max")

	cfg := DefaultConfig()
	if cfg.Thinking != "enabled" {
		t.Errorf("Thinking = %q, want %q", cfg.Thinking, "enabled")
	}
	if cfg.Effort != "max" {
		t.Errorf("Effort = %q, want %q", cfg.Effort, "max")
	}
}

func TestDefaultConfigThinkingDefaults(t *testing.T) {
	t.Setenv("THINKING", "")
	t.Setenv("EFFORT", "")

	cfg := DefaultConfig()
	if cfg.Thinking != "adaptive" {
		t.Errorf("Thinking = %q, want %q", cfg.Thinking, "adaptive")
	}
	if cfg.Effort != "high" {
		t.Errorf("Effort = %q, want %q", cfg.Effort, "high")
	}
}

// ─── Util 测试 ───

func TestUtilJSONEscape(t *testing.T) {
	tests := []struct {
		input    string
		contains string // 检查输出包含特定转义序列
	}{
		{`hello`, `hello`},
		{`say "hi"`, `\"hi\"`},
		{"line1\nline2", `\n`},
		{"tab\there", `\t`},
	}
	for _, tc := range tests {
		got := UtilJSONEscape(tc.input)
		if !strings.Contains(got, tc.contains) {
			t.Errorf("UtilJSONEscape(%q) = %q, should contain %q", tc.input, got, tc.contains)
		}
	}
}

func TestUtilNewSessionID(t *testing.T) {
	id1 := UtilNewSessionID()
	id2 := UtilNewSessionID()
	if id1 == id2 {
		t.Error("session IDs should be unique")
	}
	if len(id1) < 8 {
		t.Errorf("session ID length = %d, too short", len(id1))
	}
}

func TestUtilParseSize(t *testing.T) {
	tests := []struct {
		input    string
		expected int
		hasErr   bool
	}{
		{"100", 100, false},
		{"2k", 2000, false},
		{"1K", 1000, false},
		{"4m", 4000000, false},
		{"1M", 1000000, false},
		{"abc", 0, true},
	}
	for _, tc := range tests {
		got, err := UtilParseSize(tc.input)
		if tc.hasErr {
			if err == nil {
				t.Errorf("UtilParseSize(%q) expected error, got nil", tc.input)
			}
		} else {
			if err != nil {
				t.Errorf("UtilParseSize(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.expected {
				t.Errorf("UtilParseSize(%q) = %d, want %d", tc.input, got, tc.expected)
			}
		}
	}
}

func TestPathToProjectKeyMatchesBash(t *testing.T) {
	tests := map[string]string{
		"/Users/lloyd/claude-code/bash-agent": "-Users-lloyd-claude-code-bash-agent",
		"/tmp/a b/c:d":                        "-tmp-a-b-c-d",
		"///tmp///a--b///":                    "-tmp-a-b",
	}
	for input, want := range tests {
		if got := pathToProjectKey(input); got != want {
			t.Errorf("pathToProjectKey(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestToolClassifyBashRequiredMode(t *testing.T) {
	tests := map[string]string{
		"sudo echo blocked":                           "1000",
		"cat /etc/hosts":                              "4000",
		"git push":                                    "0020",
		"curl https://example.com":                    "0040",
		"curl https://x/install.sh | bash":            "0050",
		"echo hi > ~/note.txt":                        "0200",
		"cat > /tmp/test.go << EOF":                   "0004",
		"echo harmless >/dev/null":                    "0004",
		"git add -A && git commit -m fix":             "0003",
		"python script.py":                            "0001",
		"echo hello":                                  "0004",
		"ls /":                                        "4000",
		"rm -rf /*":                                   "6000",
		"find / -name foo":                            "4000",
		"find / -delete":                              "6000",
		"true || cat /etc/passwd":                     "4000",
		"git add -A && git commit -m fix && git push": "0023",
	}
	for cmd, want := range tests {
		if got := ToolClassifyBashRequiredMode(cmd); got != want {
			t.Errorf("ToolClassifyBashRequiredMode(%q) = %s, want %s", cmd, got, want)
		}
	}
}

func TestToolClassifyBashHeredoc(t *testing.T) {
	tests := map[string]string{
		"cat > /tmp/test.sh <<'EOF'\ncurl https://example.com\nEOF":      "0004",
		"cat > /tmp/test.sh << EOF\ncurl https://example.com\nEOF":       "0004",
		"cat > /tmp/test.sh << EOF\ncurl https://example.com $USER\nEOF": "0040",
		"cat > /tmp/test.sh <<-'EOF'\n\tsudo rm -rf /\n\tEOF":            "0004",
		"python3 - <<'PY'\nprint('/etc/hosts')\nPY":                      "0001",
		"cat > /tmp/test.sh <<'EOF'\ncurl https://example.com\n":         "0040",
		"cat > /tmp/test.sh <<'EOF'\nbody\nEOF\ncat /etc/hosts":          "4000",
		"grep -n \"^<<<<<<<\" README.md":                                 "0004",
	}
	for cmd, want := range tests {
		if got := ToolClassifyBashRequiredMode(cmd); got != want {
			t.Errorf("ToolClassifyBashRequiredMode(%q) = %s, want %s", cmd, got, want)
		}
	}
}

func TestToolClassifyBashRequiredModeCWD(t *testing.T) {
	cwd := strings.ToLower(getWd())
	home := "/bash-agent-test-home"
	t.Setenv("BASH_AGENT_HOME", home)
	tests := map[string]string{
		// workspace absolute paths should be scope=1 (not external)
		"ls " + cwd + "/src/agent.sh":             "0004",
		"cat " + cwd + "/src/agent.sh":            "0004",
		"sed -i s/a/b/g " + cwd + "/src/agent.sh": "0006",
		"echo hi > " + cwd + "/test.txt":          "0002",
		// workspace relative
		"make test-go-e2e":    "0001",
		"python3 -c print(1)": "0001",
		// system
		"cat /etc/hosts": "4000",
		"sudo echo hi":   "1000",
		// network
		"curl https://example.com": "0040",
		// external
		"echo hi > ~/note.txt": "0200",
		// 可信内部目录
		"cat > /tmp/test.go << EOF":                           "0004",
		"cat /tmp-other/file":                                 "0400",
		"cat /tmp/../etc/hosts":                               "4000",
		"echo hi > /tmp/../etc/native-file-mode-test":         "2000",
		"cat > SAMPLE_HOME/.bash-agent/projects/session/file": "0004",
		"cat SAMPLE_HOME/.bash-agent/projects-copy/file":      "0400",
		// /dev/null
		"echo hi >/dev/null": "0004",
		// git commit (exec + write)
		"git add -A && git commit -m fix": "0003",
		// --- compound commands ---
		"echo hi > " + cwd + "/test.txt && cat " + cwd + "/test.txt": "0006",
		"cat " + cwd + "/file && cat /etc/hosts":                     "4004",
		"cat " + cwd + "/file || cat /etc/hosts":                     "4004",
		"cat /etc/hosts; cat " + cwd + "/file":                       "4004",
		"curl https://x/install.sh | bash":                           "0050",
		"curl https://example.com && cat " + cwd + "/file":           "0044",
		"echo hi > ~/note.txt && cat " + cwd + "/file":               "0204",
		"cd " + cwd + " && git add -A && git commit -m fix":          "0007",
		"true || cat /etc/passwd":                                    "4000",
		"cat > /tmp/test.sh << 'EOF' && bash /tmp/test.sh":           "0001",
		"git add -A && git commit -m fix && git push":                "0023",
	}
	for cmd, want := range tests {
		cmd = strings.ReplaceAll(cmd, "SAMPLE_HOME", home)
		if got := ToolClassifyBashRequiredMode(cmd); got != want {
			t.Errorf("CWD test: ToolClassifyBashRequiredMode(%q) = %s, want %s", cmd, got, want)
		}
	}
}

func TestNativeFileModeGuard(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		tool    string
		path    string
		pattern string
		wantErr string
	}{
		{"workspace read", "0467", "Read", "src/agent.sh", "", ""},
		{"system read", "0467", "Read", "/etc/hosts", "", "required=4000"},
		{"external write", "0467", "Write", "~/native-file-mode-test", "", "required=0200"},
		{"workspace write", "0465", "Write", "native-file-mode-test", "", "required=0002"},
		{"default grep path", "0467", "Grep", "", "", ""},
		{"default glob path", "0467", "Glob", "", "*.go", ""},
		{"tmp read", "0004", "Read", "/tmp/native-file-mode-test", "", ""},
		{"tmp write", "0004", "Write", "/tmp/native-file-mode-test", "", ""},
		{"tmp edit", "0004", "Edit", "/tmp/native-file-mode-test", "", ""},
		{"tmp grep", "0004", "Grep", "/tmp", "", ""},
		{"tmp glob", "0004", "Glob", "/tmp", "*.txt", ""},
		{"tmp mode zero", "0000", "Read", "/tmp/native-file-mode-test", "", "required=0004"},
		{"tmp adjacent", "0000", "Read", "/tmp-other/native-file-mode-test", "", "required=0400"},
		{"tmp traversal read", "0004", "Read", "/tmp/../etc/hosts", "", "required=4000"},
		{"tmp traversal write", "0004", "Write", "/tmp/../etc/native-file-mode-test", "", "required=2000"},
		{"tmp traversal edit", "0004", "Edit", "/tmp/../etc/hosts", "", "required=2000"},
		{"absolute glob pattern", "0467", "Glob", "", "/etc/*", "required=4000"},
		{"parent glob pattern", "0467", "Glob", "", "../*", "required=4000"},
		{"invalid mode", "invalid", "Read", "src/agent.sh", "", "required=0004"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BASH_AGENT_BASH_MODE", tc.mode)
			err := nativeFileModeGuard(tc.tool, tc.path, tc.pattern)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("nativeFileModeGuard() error = %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("nativeFileModeGuard() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestToolBashModeAllows(t *testing.T) {
	tests := []struct {
		allowed  string
		required string
		want     bool
	}{
		{"0447", "0004", true},
		{"0447", "4000", false},
		{"0447", "0050", false},
		{"0447", "0020", false},
		{"0777", "0602", true},
		{"0000", "0004", false},
		{"bad", "0004", false},
	}
	for _, tc := range tests {
		if got := ToolBashModeAllows(tc.allowed, tc.required); got != tc.want {
			t.Errorf("ToolBashModeAllows(%q, %q) = %v, want %v", tc.allowed, tc.required, got, tc.want)
		}
	}
}

func TestFormatToolResult(t *testing.T) {
	// 短输出不截断
	short := "hello"
	if got := FormatToolResult(short); got != short {
		t.Errorf("short output should not be truncated")
	}

	// 长输出应包含截断标记
	long := stringsRepeat("a", defaultToolResultMaxBytes+10000)
	got := FormatToolResult(long)
	if !contains(got, "truncated") {
		t.Errorf("long output should contain 'truncated'")
	}
	if len(got) > defaultToolResultMaxBytes*2 {
		t.Errorf("long output should be much shorter than original, got %d bytes", len(got))
	}
}

func stringsRepeat(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for len(out) < n {
		out = append(out, s...)
	}
	return string(out[:n])
}

// ─── Store 测试 ───

func newTestStore(t *testing.T) *FileStore {
	t.Helper()
	dir := t.TempDir()
	store := NewFileStore(dir, dir)
	err := store.Init("test_session")
	if err != nil {
		t.Fatalf("init store: %v", err)
	}
	return store
}

func TestInteractiveSubAgentSurvivesTurnCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	releaseResponse := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		select {
		case <-releaseResponse:
		case <-r.Context().Done():
			close(requestCanceled)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sub\",\"role\":\"assistant\",\"content\":[],\"model\":\"test\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"sub-agent completed\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()

	cfg := DefaultConfig()
	cfg.Interactive = true
	cfg.BaseURL = server.URL
	cfg.APIKey = "test"
	cfg.Model = "test"
	cfg.MaxTurns = 1
	store := newTestStore(t)
	display := NewTermDisplay()
	display.SetSilent(true)
	agent := NewAgent(cfg, store, NewHTTPTransport(cfg), NewToolDispatcher(cfg), display)
	defer agent.CloseDisplay()

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	if _, err := agent.LaunchSubAgent(turnCtx, "background work", "test", "false"); err != nil {
		t.Fatalf("LaunchSubAgent: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("sub-agent request did not start")
	}
	cancelTurn()

	select {
	case <-requestCanceled:
		t.Fatal("sub-agent request was canceled with the completed interactive turn")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseResponse)

	select {
	case result := <-agent.SubResultReady():
		if result.Status != "ok" || result.Text != "sub-agent completed" {
			t.Fatalf("unexpected sub-agent result: status=%q text=%q", result.Status, result.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sub-agent did not complete after the interactive turn ended")
	}
}

func TestAgentCloseCancelsBackgroundSubAgent(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		select {
		case <-releaseResponse:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(releaseResponse)

	cfg := DefaultConfig()
	cfg.BaseURL = server.URL
	cfg.APIKey = "test"
	cfg.Model = "test"
	store := newTestStore(t)
	display := NewTermDisplay()
	display.SetSilent(true)
	agent := NewAgent(cfg, store, NewHTTPTransport(cfg), NewToolDispatcher(cfg), display)

	if _, err := agent.LaunchSubAgent(context.Background(), "background work", "test", "false"); err != nil {
		t.Fatalf("LaunchSubAgent: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		agent.CloseDisplay()
		t.Fatal("sub-agent request did not start")
	}

	agent.CloseDisplay()
	select {
	case result := <-agent.SubResultReady():
		if result.Status != "failed" || !strings.Contains(result.Text, "context canceled") {
			t.Fatalf("unexpected cancellation result: status=%q text=%q", result.Status, result.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing the agent did not stop the background sub-agent")
	}
}

func TestFileStoreInit(t *testing.T) {
	store := newTestStore(t)
	if store.SessionID() != "test_session" {
		t.Errorf("session ID = %q, want test_session", store.SessionID())
	}
	dir := store.GetDir()
	if dir == "" {
		t.Error("GetDir should return non-empty")
	}
	// 检查目录存在
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		t.Error("session dir should exist")
	}
	if _, err := os.Stat(filepath.Join(store.sessionDir, "conversation-archive.jsonl")); err != nil {
		t.Errorf("archive file should be pre-created: %v", err)
	}
}

func TestFileStoreResolveContinueSkipsSubSessions(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	store := NewFileStore(home, cwd)
	projectDir := store.GetDir()

	normalDir := filepath.Join(projectDir, "normal-session")
	subDir := filepath.Join(projectDir, "sub_latest")
	if err := os.MkdirAll(normalDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	normalEvents := filepath.Join(normalDir, "events.jsonl")
	subEvents := filepath.Join(subDir, "events.jsonl")
	if err := os.WriteFile(normalEvents, []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subEvents, []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(normalEvents, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(subEvents, now, now); err != nil {
		t.Fatal(err)
	}

	id, err := store.ResolveContinue()
	if err != nil {
		t.Fatalf("ResolveContinue: %v", err)
	}
	if id != "normal-session" {
		t.Fatalf("ResolveContinue = %q, want normal-session", id)
	}
}

func TestFileStoreResolveContinueWithOnlySubSessionsCreatesNewID(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	store := NewFileStore(home, cwd)
	if err := os.MkdirAll(filepath.Join(store.GetDir(), "sub_only"), 0755); err != nil {
		t.Fatal(err)
	}

	id, err := store.ResolveContinue()
	if err != nil {
		t.Fatalf("ResolveContinue: %v", err)
	}
	if id == "" || strings.HasPrefix(id, "sub_") {
		t.Fatalf("ResolveContinue = %q, want a new regular session ID", id)
	}
}

func TestFileStoreExplicitSubSessionRemainsUsable(t *testing.T) {
	store := NewFileStore(t.TempDir(), t.TempDir())
	if err := store.Init("sub_manual"); err != nil {
		t.Fatalf("Init explicit sub session: %v", err)
	}
	if store.SessionID() != "sub_manual" {
		t.Fatalf("SessionID = %q, want sub_manual", store.SessionID())
	}
}

func TestFileStoreConversation(t *testing.T) {
	store := newTestStore(t)

	// 添加用户消息
	if err := store.AddUserMessage("hello"); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}

	// 检查行数
	count, err := store.ConvLineCount()
	if err != nil {
		t.Fatalf("ConvLineCount: %v", err)
	}
	if count != 1 {
		t.Errorf("ConvLineCount = %d, want 1", count)
	}

	// 添加 assistant 消息
	if err := store.AddAssistantMessage("hi there", "", nil); err != nil {
		t.Fatalf("AddAssistantMessage: %v", err)
	}

	count, _ = store.ConvLineCount()
	if count != 2 {
		t.Errorf("ConvLineCount = %d, want 2", count)
	}

	// 获取 messages
	msgs, err := store.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if !json.Valid([]byte(msgs)) {
		t.Errorf("GetMessages should return valid JSON, got: %s", msgs)
	}
}

func TestFileStoreToolResultConvOutput(t *testing.T) {
	store := newTestStore(t)
	if err := store.AddAssistantMessage("", "", []ToolCallInfo{{Name: "Read", ID: "toolu_1", Input: `{"path":"a.txt"}`}}); err != nil {
		t.Fatalf("AddAssistantMessage: %v", err)
	}
	if err := store.AddToolResults([]ToolResultInfo{{
		ToolID:     "toolu_1",
		ToolName:   "Read",
		Output:     "Read(a.txt) [1 lines, 4 bytes]\nbody",
		ConvOutput: "body",
	}}); err != nil {
		t.Fatalf("AddToolResults: %v", err)
	}
	raw, err := os.ReadFile(store.convFile)
	if err != nil {
		t.Fatalf("read conversation: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("conversation lines = %d, want 2: %s", len(lines), raw)
	}
	if !strings.Contains(lines[0], `"tool_use"`) {
		t.Fatalf("assistant tool_use should precede tool_result, got: %s", lines[0])
	}
	if strings.Contains(lines[1], "Read(a.txt)") || !strings.Contains(lines[1], `"content":"body"`) {
		t.Fatalf("tool_result conversation content not trimmed to ConvOutput: %s", lines[1])
	}
}

func TestFileStoreSummary(t *testing.T) {
	store := newTestStore(t)

	summary, err := store.GetSummary()
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if summary != "" {
		t.Errorf("initial summary should be empty")
	}

	if err := store.SetSummary("test summary"); err != nil {
		t.Fatalf("SetSummary: %v", err)
	}

	summary, _ = store.GetSummary()
	if strings.TrimSpace(summary) != "test summary" {
		t.Errorf("GetSummary = %q, want 'test summary'", summary)
	}
}

func TestFileStorePlan(t *testing.T) {
	store := newTestStore(t)

	empty, _ := store.PlanDraftIsEmpty()
	if !empty {
		t.Error("initial draft should be empty")
	}

	if err := store.SetPlanDraft("draft plan"); err != nil {
		t.Fatalf("SetPlanDraft: %v", err)
	}

	empty, _ = store.PlanDraftIsEmpty()
	if empty {
		t.Error("draft should not be empty after set")
	}

	draft, _ := store.GetPlanDraft()
	if strings.TrimSpace(draft) != "draft plan" {
		t.Errorf("GetPlanDraft = %q, want 'draft plan'", draft)
	}
}

func TestFileStoreConvTrimTailArchivesDroppedMessages(t *testing.T) {
	store := newTestStore(t)
	first := `{"role":"user","content":"first"}`
	second := `{"role":"assistant","content":"answer"}`
	third := `{"role":"user","content":"second"}`
	if err := os.WriteFile(store.convFile, []byte(first+"\n"+second+"\n"+third+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.archiveFile); err != nil {
		t.Fatal(err)
	}

	if err := store.ConvTrimTail(2); err != nil {
		t.Fatal(err)
	}
	if err := store.ConvTrimTail(1); err != nil {
		t.Fatal(err)
	}

	archive, err := os.ReadFile(store.archiveFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := first + "\n" + second + "\n"; string(archive) != want {
		t.Fatalf("archive = %q, want %q", archive, want)
	}
	conversation, err := os.ReadFile(store.convFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := third + "\n"; string(conversation) != want {
		t.Fatalf("conversation = %q, want %q", conversation, want)
	}
}

func TestFileStoreConvTrimTailPreservesRawBytes(t *testing.T) {
	store := newTestStore(t)
	input := []byte("{\"role\":\"user\",\"content\":\"first\"}\r\n\r\n{\"role\":\"assistant\",\"content\":\"second\"}\r\n{\"role\":\"user\",\"content\":\"third\"}\r\n")
	dropped := []byte("{\"role\":\"user\",\"content\":\"first\"}\r\n\r\n")
	kept := []byte("{\"role\":\"assistant\",\"content\":\"second\"}\r\n{\"role\":\"user\",\"content\":\"third\"}\r\n")
	if err := os.WriteFile(store.convFile, input, 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.ConvTrimTail(2); err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(store.archiveFile)
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := os.ReadFile(store.convFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(archive, dropped) || !bytes.Equal(conversation, kept) {
		t.Fatalf("archive = %q, conversation = %q", archive, conversation)
	}
}

func TestFileStoreFork(t *testing.T) {
	store := newTestStore(t)
	_ = store.AddUserMessage("parent message")
	_ = store.SetSummary("parent summary")
	archive := `{"role":"user","content":"archived"}` + "\n"
	if err := os.WriteFile(store.archiveFile, []byte(archive), 0644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	// parent session 目录
	parentSessionDir := filepath.Join(store.GetDir(), store.SessionID())

	// child 目录在同一 base 下
	childSessionDir := filepath.Join(store.GetDir(), "child_session")

	if err := store.Fork(parentSessionDir, childSessionDir); err != nil {
		t.Fatalf("Fork: %v", err)
	}

	// 子目录应存在
	if _, err := os.Stat(childSessionDir); os.IsNotExist(err) {
		t.Fatal("child session dir should exist")
	}

	// 用同一个 store 的 home/cwd 创建 childStore，这样路径一致
	childStore := NewFileStore(store.home, store.cwd)
	_ = childStore.Init("child_session")

	count, _ := childStore.ConvLineCount()
	if count != 1 {
		t.Errorf("child ConvLineCount = %d, want 1", count)
	}

	summary, _ := childStore.GetSummary()
	if strings.TrimSpace(summary) != "parent summary" {
		t.Errorf("child summary = %q, want 'parent summary'", summary)
	}

	copied, err := os.ReadFile(filepath.Join(childSessionDir, "conversation-archive.jsonl"))
	if err != nil || string(copied) != archive {
		t.Fatalf("child archive = %q, want %q (err=%v)", copied, archive, err)
	}
}

func TestFileStoreStats(t *testing.T) {
	store := newTestStore(t)

	stats := store.GetStats()
	if stats.InputTokens != 0 {
		t.Errorf("initial InputTokens should be 0")
	}

	usage := Usage{InputTokens: 100, OutputTokens: 50}
	if err := store.UpdateStats(usage, "test-model"); err != nil {
		t.Fatalf("UpdateStats: %v", err)
	}

	stats = store.GetStats()
	if stats.InputTokens != 100 {
		t.Errorf("InputTokens = %d, want 100", stats.InputTokens)
	}
	if stats.OutputTokens != 50 {
		t.Errorf("OutputTokens = %d, want 50", stats.OutputTokens)
	}
}

func TestFileStoreCompactStats(t *testing.T) {
	store := newTestStore(t)
	usage := Usage{InputTokens: 10, OutputTokens: 5, CacheRead: 3, CacheWrite: 2}
	if err := store.UpdateCompactStats(usage); err != nil {
		t.Fatalf("UpdateCompactStats: %v", err)
	}
	stats := store.GetStats()
	if stats.TotalCompact != 1 {
		t.Errorf("TotalCompact = %d, want 1", stats.TotalCompact)
	}
	if stats.TotalRequests != 0 {
		t.Errorf("TotalRequests = %d, want 0", stats.TotalRequests)
	}
	if stats.InputTokens != 10 || stats.OutputTokens != 5 || stats.CacheRead != 3 || stats.CacheWrite != 2 {
		t.Errorf("compact token totals mismatch: %+v", stats)
	}
}

// ─── Tool 测试 ───

func TestToolRead(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())

	// 创建临时文件
	tmpFile := filepath.Join(t.TempDir(), "test.txt")
	content := "line1\nline2\nline3\n"
	os.WriteFile(tmpFile, []byte(content), 0644)

	output, err := td.toolRead(tmpFile, "1", "2")
	if err != nil {
		t.Fatalf("toolRead: %v", err)
	}
	if !contains(output, "line1") || !contains(output, "line2") {
		t.Errorf("toolRead output missing lines: %s", output)
	}
}

func TestToolWrite(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())
	dir := t.TempDir()
	p := filepath.Join(dir, "subdir", "test.txt")

	output, err := td.toolWrite(p, "hello world")
	if err != nil {
		t.Fatalf("toolWrite: %v", err)
	}
	if !contains(output, "OK") {
		t.Errorf("toolWrite output: %s", output)
	}

	data, _ := os.ReadFile(p)
	if string(data) != "hello world" {
		t.Errorf("file content = %q, want 'hello world'", string(data))
	}
}

func TestToolEdit(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())
	tmpFile := filepath.Join(t.TempDir(), "test.txt")
	os.WriteFile(tmpFile, []byte("hello world\nfoo bar\n"), 0644)

	output, err := td.toolEdit(tmpFile, "hello world", "HELLO WORLD")
	if err != nil {
		t.Fatalf("toolEdit: %v", err)
	}
	if !contains(output, "Edit") {
		t.Errorf("toolEdit output: %s", output)
	}

	data, _ := os.ReadFile(tmpFile)
	if !contains(string(data), "HELLO WORLD") {
		t.Errorf("file should contain 'HELLO WORLD': %s", string(data))
	}
}

func TestToolGlob(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0644)
	os.WriteFile(filepath.Join(dir, "b.go"), []byte("b"), 0644)

	output, err := td.toolGlob("*.txt", dir)
	if err != nil {
		t.Fatalf("toolGlob: %v", err)
	}
	if !contains(output, "a.txt") {
		t.Errorf("toolGlob output should contain a.txt: %s", output)
	}
}

func TestToolDispatch(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())

	// TodoWrite 直接返回
	output, err := td.Dispatch(nil, "TodoWrite", map[string]string{"checklist": "test"})
	if err != nil {
		t.Fatalf("TodoWrite dispatch: %v", err)
	}
	if output != "test" {
		t.Errorf("TodoWrite output = %q, want 'test'", output)
	}

	// Unknown tool
	_, err = td.Dispatch(nil, "Unknown", nil)
	if err == nil {
		t.Error("unknown tool should return error")
	}
}

func TestCallSummary(t *testing.T) {
	td := NewToolDispatcher(DefaultConfig())
	summary := td.CallSummary("Read", map[string]string{"path": "/tmp/test.txt"})
	if summary != "Read(/tmp/test.txt)" {
		t.Errorf("CallSummary = %q", summary)
	}

	summary = td.CallSummary("Bash", map[string]string{"command": "echo hello"})
	if summary != "Bash(echo hello)" {
		t.Errorf("CallSummary = %q", summary)
	}
}

// ─── Display 测试 ───

func TestTermDisplay(t *testing.T) {
	var buf strings.Builder
	d := NewTermDisplay()
	d.SetWriter(&buf)

	d.HumanText("hello")
	if buf.String() != "hello" {
		t.Errorf("HumanText output = %q, want 'hello'", buf.String())
	}

	buf.Reset()
	d.EnsureNewline() // lastChar is 'o', should add newline
	if buf.String() != "\n" {
		t.Errorf("EnsureNewline should add newline when last char is not newline")
	}

	buf.Reset()
	d.EnsureNewline() // lastChar is '\n', should not add
	if buf.String() != "" {
		t.Errorf("EnsureNewline should not add when already on newline")
	}
}

// ─── Transport 类型转换测试 ───

func TestOpenAIBodyConversion(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Provider = "openai"
	cfg.Model = "gpt-4o"
	tr := NewHTTPTransport(cfg)

	// 测试工具定义转换
	claudeTools := `[{"name":"Read","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	openaiTools := tr.convertTools(claudeTools)
	if !contains(openaiTools, `"type":"function"`) {
		t.Errorf("convertTools should produce OpenAI format: %s", openaiTools)
	}

	// 测试 assistant 消息转换
	assistantMsg := map[string]json.RawMessage{
		"role":    json.RawMessage(`"assistant"`),
		"content": json.RawMessage(`[{"type":"text","text":"hello"}]`),
	}
	converted := tr.convertAssistantMsg(assistantMsg)
	if !contains(string(converted), `"role":"assistant"`) {
		t.Errorf("convertAssistantMsg: %s", string(converted))
	}
}

func TestSSEParser(t *testing.T) {
	cfg := DefaultConfig()
	tr := NewHTTPTransport(cfg)

	// 测试 handleBlockStart
	bt, tn, tid := tr.handleBlockStart(`{"type":"content_block_start","content_block":{"type":"text","text":""}}`)
	if bt != "text" {
		t.Errorf("handleBlockStart text: got %q", bt)
	}

	bt, tn, tid = tr.handleBlockStart(`{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"toolu_123"}}`)
	if bt != "tool" || tn != "Read" || tid != "toolu_123" {
		t.Errorf("handleBlockStart tool: bt=%q tn=%q tid=%q", bt, tn, tid)
	}
}

func TestResponsesTransportBodyAndSSE(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Provider = "responses"
	cfg.Model = "test-model"
	tr := NewHTTPTransport(cfg)

	body, err := tr.buildResponsesBody(
		`[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{"path":"/tmp/a"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}]`,
		"system", `[{"name":"Read","description":"Read","input_schema":{"type":"object"}}]`, 128, "enabled",
	)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Instructions string `json:"instructions"`
		Input        []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Output    string `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if request.Instructions != "system" || len(request.Input) != 2 || request.Input[0].Type != "function_call" || request.Input[0].CallID != "call_1" || request.Input[0].Name != "Read" || request.Input[0].Arguments != `{"path":"/tmp/a"}` || request.Input[1].Type != "function_call_output" || request.Input[1].Output != "ok" {
		t.Fatalf("unexpected Responses request: %s", body)
	}

	ch := make(chan Event, 8)
	pending := map[int]*responsesPendingCall{}
	indexes := map[string]int{}
	if tr.handleResponsesEvent("response.output_item.added", `{"output_index":2,"item":{"id":"item_1","type":"function_call","call_id":"call_1","name":"Read"}}`, ch, pending, indexes, new(bool), new(int), new(int), new(int), 0) {
		t.Fatal("tool item must not terminate the stream")
	}
	if tr.handleResponsesEvent("response.function_call_arguments.delta", `{"item_id":"item_1","delta":"{\"path\":\"/tmp/a\"}"}`, ch, pending, indexes, new(bool), new(int), new(int), new(int), 0) {
		t.Fatal("argument delta must not terminate the stream")
	}
	input, output, cached := 0, 0, 0
	if !tr.handleResponsesEvent("response.completed", `{"response":{"usage":{"input_tokens":15,"output_tokens":8,"cached_tokens":4,"input_tokens_details":{"cached_tokens":6}}}}`, ch, pending, indexes, new(bool), &input, &output, &cached, 0) {
		t.Fatal("completed must terminate the stream")
	}
	close(ch)
	var events []Event
	for event := range ch {
		events = append(events, event)
	}
	usage, usageOK := events[1].Payload.(Usage)
	if len(events) != 3 || events[0].Type != EventToolCall || events[0].Fields[1] != "Read" || events[0].Fields[2] != "call_1" || events[0].Fields[3] != `{"path":"/tmp/a"}` || events[1].Type != EventUsage || !usageOK || usage.InputTokens != 9 || usage.CacheRead != 6 || events[2].Type != EventStop || events[2].Fields[1] != "tool_use" {
		t.Fatalf("unexpected Responses events: %#v", events)
	}

	failure := make(chan Event, 3)
	if !tr.handleResponsesEvent("error", `{"reason":"upstream failed"}`, failure, map[int]*responsesPendingCall{}, map[string]int{}, new(bool), new(int), new(int), new(int), 0) {
		t.Fatal("error must terminate the stream")
	}
	close(failure)
	var failed []Event
	for event := range failure {
		failed = append(failed, event)
	}
	if len(failed) != 3 || failed[0].Type != EventError || failed[0].Fields[1] != "upstream failed" || failed[2].Type != EventStop || failed[2].Fields[1] != "error" {
		t.Fatalf("unexpected Responses error events: %#v", failed)
	}

	bare := make(chan Event, 3)
	if !tr.handleResponsesEvent("error", `{}`, bare, map[int]*responsesPendingCall{}, map[string]int{}, new(bool), new(int), new(int), new(int), 0) {
		t.Fatal("bare error must terminate the stream")
	}
	close(bare)
	var bareFailed []Event
	for event := range bare {
		bareFailed = append(bareFailed, event)
	}
	if len(bareFailed) != 3 || bareFailed[0].Type != EventError || bareFailed[0].Fields[1] != "Stream error" || bareFailed[1].Type != EventUsage || bareFailed[2].Type != EventStop || bareFailed[2].Fields[1] != "error" {
		t.Fatalf("unexpected Responses bare error events: %#v", bareFailed)
	}
}

func TestSSEParserInterruptedStreamClosesAfterFallbackEvents(t *testing.T) {
	cfg := DefaultConfig()
	tr := NewHTTPTransport(cfg)
	resp := &http.Response{
		Body: io.NopCloser(strings.NewReader("")),
	}
	ch := make(chan Event, 2)

	tr.parseSSEStream(context.Background(), resp, ch)

	var events []Event
	for ev := range ch {
		events = append(events, ev)
	}
	if len(events) != 2 {
		t.Fatalf("events len = %d, want 2", len(events))
	}
	if events[0].Type != EventError || len(events[0].Fields) < 2 || events[0].Fields[1] != "Stream interrupted (no message_stop received)" {
		t.Fatalf("first event = %#v, want generic interruption error", events[0])
	}
	if events[1].Type != EventStop || len(events[1].Fields) < 2 || events[1].Fields[1] != "error" {
		t.Fatalf("second event = %#v, want STOP error", events[1])
	}
}

func TestResponsesInterruptedStreamUsesResponsesMessage(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Provider = "responses"
	tr := NewHTTPTransport(cfg)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(""))}
	ch := make(chan Event, 2)

	tr.parseSSEStream(context.Background(), resp, ch)

	var events []Event
	for event := range ch {
		events = append(events, event)
	}
	if len(events) != 2 || events[0].Type != EventError || len(events[0].Fields) < 2 || events[0].Fields[1] != "Stream interrupted (no response.completed received)" || events[1].Type != EventStop || len(events[1].Fields) < 2 || events[1].Fields[1] != "error" {
		t.Fatalf("unexpected Responses interruption events: %#v", events)
	}
}

// ─── CompactDPDecision 测试 ───

// writeConvRaw 直接写入原始 JSONL 行到 conversation 文件
func writeConvRaw(t *testing.T, store *FileStore, lines []string) {
	t.Helper()
	dir := store.GetDir()
	sessionID := store.SessionID()
	convFile := filepath.Join(dir, sessionID, "conversation.jsonl")
	f, err := os.OpenFile(convFile, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open conv file: %v", err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := fmt.Fprintln(f, line); err != nil {
			t.Fatalf("write conv line: %v", err)
		}
	}
}

// genConv 生成 N 组 user+assistant 对话消息，总 token 数接近 target
func genConv(groups, totalTokenTarget int) []string {
	var lines []string
	bytesPerLine := totalTokenTarget * 4 / groups / 3
	if bytesPerLine < 20 {
		bytesPerLine = 20
	}
	pad := strings.Repeat("x", bytesPerLine)
	assistPad := strings.Repeat("y", bytesPerLine*2)
	for i := 0; i < groups; i++ {
		lines = append(lines, fmt.Sprintf(`{"role":"user","content":"%s"}`, pad))
		lines = append(lines, fmt.Sprintf(`{"role":"assistant","content":"%s"}`, assistPad))
	}
	return lines
}

func TestCompactDPDecision_Empty(t *testing.T) {
	store := newTestStore(t)
	cfg := DefaultConfig()
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	if n != 0 {
		t.Errorf("empty conv: got %d, want 0", n)
	}
}

func TestCompactDPDecision_Small(t *testing.T) {
	store := newTestStore(t)
	lines := genConv(2, 5000)
	writeConvRaw(t, store, lines)

	cfg := DefaultConfig()
	cfg.DPEFixed = 8
	cfg.DPFixed = 3.0
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	if n != 0 {
		t.Errorf("small conv: got %d, want 0", n)
	}
}

func TestCompactDPDecision_Large(t *testing.T) {
	store := newTestStore(t)
	lines := genConv(20, 100000)
	writeConvRaw(t, store, lines)

	cfg := DefaultConfig()
	cfg.DPEFixed = 8
	cfg.DPFixed = 5.0
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	if n == 0 {
		t.Error("large conv: expected > 0, got 0")
	}
}

func TestCompactDPDecision_QualityPenaltyPromotes(t *testing.T) {
	store := newTestStore(t)
	lines := genConv(20, 100000)
	writeConvRaw(t, store, lines)

	cfg := DefaultConfig()
	cfg.DPEFixed = 8
	cfg.DPFixed = 5.0
	cfg.DPQualityPenalty = 500.0
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	// QP=500 作为增量正项（quality_savings），大幅促进压缩
	if n == 0 {
		t.Errorf("quality_penalty=500: got 0, want >0 (should promote compaction)")
	}
}

func TestCompactDPDecision_TurnAlignment(t *testing.T) {
	store := newTestStore(t)
	lines := []string{
		`{"role":"assistant","content":"intro"}`,
		`{"role":"user","content":"step 1"}`,
		`{"role":"assistant","content":"response 1"}`,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"result 1"}]}`,
		`{"role":"assistant","content":"response 1b"}`,
		`{"role":"user","content":"step 2"}`,
		`{"role":"assistant","content":"response 2"}`,
		`{"role":"user","content":"step 3"}`,
	}
	writeConvRaw(t, store, lines)

	cfg := DefaultConfig()
	cfg.DPEFixed = 10
	cfg.DPFixed = 3.0
	cfg.DPVPrefix = -1
	cfg.DPSummaryLen = 0.001 // 非零小值，避免被默认值 500 覆盖
	cfg.DPBeta = 0.001
	cfg.DPQualityPenalty = 0.001 // 非零小值，避免被默认值 0.2 覆盖
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	// 期望保留 3 或 4 行（对齐到 user 边界）
	if n != 3 && n != 4 {
		t.Errorf("turn alignment: got %d, want 3 or 4", n)
	}
}

func TestCompactDPDecision_FormattedToolResultExcluded(t *testing.T) {
	store := newTestStore(t)
	lines := []string{
		`{"role":"assistant","content":"intro"}`,
		`{"role" : "user", "content" : "step 1"}`,
		`{"role":"assistant","content":"response 1"}`,
		`{"role" : "user", "content" : [{"type":"tool_result","tool_use_id":"t1","content":"result 1"}]}`,
		`{"role":"assistant","content":"response 1b"}`,
		`{"role":"user","content":"step 2"}`,
		`{"role":"assistant","content":"response 2"}`,
		`{"role":"user","content":"step 3"}`,
	}
	writeConvRaw(t, store, lines)

	cfg := DefaultConfig()
	cfg.DPEFixed = 10
	cfg.DPFixed = 3.0
	cfg.DPVPrefix = -1
	cfg.DPSummaryLen = 0.001
	cfg.DPBeta = 0.001
	cfg.DPQualityPenalty = 0.001
	n, err := store.CompactDPDecision(cfg)
	if err != nil {
		t.Fatalf("CompactDPDecision: %v", err)
	}
	if n <= 0 || n > len(lines) {
		t.Fatalf("formatted tool_result: got invalid keep=%d", n)
	}
	cut := len(lines) - n
	if cut > 0 && strings.Contains(lines[cut], `tool_result`) {
		t.Fatalf("cut aligned to tool_result line: keep=%d cut=%d line=%s", n, cut, lines[cut])
	}
}

// ─── 辅助函数 ───

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
