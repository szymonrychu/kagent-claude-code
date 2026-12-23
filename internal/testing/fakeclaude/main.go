// Command fakeclaude is a scripted stand-in for the interactive claude TUI, used by the PTY and
// session tests. It needs a TTY, prints a banner, answers boot dialogs (Down then CR), shows the
// "? for shortcuts" footer, takes bracketed pastes submitted by a CR in a later read, honours ESC
// as an interrupt, queues input typed while busy, calls the http hooks of its --settings file and
// writes a transcript JSONL.
//
// Environment:
//
//	CLAUDE_CONFIG_DIR             config root; transcripts go to projects/<dir>/<session>.jsonl
//	CLAUDE_CODE_PROJECT_DIR_NAME  transcript project dir name (default "workdir")
//	FAKE_CLAUDE_SCENARIO          scenario JSON, a file path or inline JSON
//	FAKE_CLAUDE_LOG               file receiving one JSON line per launch, input chunk, hook, turn
//
// Scenario:
//
//	{"boot": {"dialogs": ["bypass","trust","auto"], "min_seconds": 0.3, "no_footer": false,
//	          "hang": false, "no_session_start": false},
//	 "turns": [{"match": "regex", "no_stop": false, "ignore_esc": 0, "drop_queue": false, "steps": [...]}]}
//
// Steps (first turn whose regex matches the prompt runs; default: reply "echo: <prompt>"):
//
//	{"text": s}  {"thinking": s}  {"sleep": seconds}  {"print": raw screen text}  {"exit": code}
//	{"tool": name, "input": {...}, "result": s, "sleep": seconds, "fail": bool, "permission": bool,
//	 "echo_input": bool}
//
// A tool step blocks on the PreToolUse http hook; the hook's allow may carry updatedInput, which
// replaces the input, and echo_input makes the tool result the JSON of the input it ran with. A
// deny gives the result "Hook denied this tool: <reason>". The log gets a "pretool" line with the
// decision. "--version" prints FAKE_CLAUDE_VERSION (default "9.9.9 (Claude Code)") and exits.
//
// A tool step with "permission" draws the permission prompt after PreToolUse allows and waits for
// CR or 1 (run the tool) or ESC (interrupt). Text typed while busy is queued and written to the
// transcript as a queued_command attachment at the next tool boundary; Ctrl+Enter (send now)
// delivers it at once, also in the middle of a sleep. Text still queued when the turn ends runs as
// a turn of its own, also after an interrupt.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
	keyDown    = "\x1b[B"
	keyCtrlEnt = "\x1b[13;5u"
	footerText = "? for shortcuts"
)

type step struct {
	Text       *string        `json:"text"`
	Thinking   *string        `json:"thinking"`
	Sleep      *float64       `json:"sleep"`
	Print      *string        `json:"print"`
	Exit       *int           `json:"exit"`
	Tool       string         `json:"tool"`
	Input      map[string]any `json:"input"`
	Result     string         `json:"result"`
	Fail       bool           `json:"fail"`
	Permission bool           `json:"permission"`
	// EchoInput makes the tool result the JSON of the input the tool ran with (after a hook's
	// updatedInput), so tests see what the hook changed.
	EchoInput bool `json:"echo_input"`
}

type turnSpec struct {
	Match     string `json:"match"`
	Steps     []step `json:"steps"`
	NoStop    bool   `json:"no_stop"`
	IgnoreEsc int    `json:"ignore_esc"`
	// DropQueue discards the text still queued when the turn ends instead of running it.
	DropQueue bool `json:"drop_queue"`
}

type scenario struct {
	Boot struct {
		Dialogs        []string `json:"dialogs"`
		MinSeconds     *float64 `json:"min_seconds"`
		NoFooter       bool     `json:"no_footer"`
		Hang           bool     `json:"hang"`
		NoSessionStart bool     `json:"no_session_start"`
		// StartDelay is a silent wait before the first output (a slow process start).
		StartDelay float64 `json:"start_delay_seconds"`
	} `json:"boot"`
	Turns []turnSpec `json:"turns"`
}

var dialogText = map[string]string{
	"bypass": "WARNING: Claude Code running in Bypass Permissions mode\r\n 1. No, exit\r\n 2. Yes, I accept\r\n",
	"trust":  "Is this a project you created or one you trust?\r\n 1. Yes, I trust this folder\r\n 2. No, exit\r\n",
	"auto":   "Make auto mode your default permission mode?\r\n 1. Yes, switch\r\n 2. No\r\n",
}

type queued struct {
	text string
	now  bool
}

type fake struct {
	sc          scenario
	sessionID   string
	settings    map[string]any
	transcript  string
	logPath     string
	outMu       sync.Mutex
	logMu       sync.Mutex
	trMu        sync.Mutex
	stateMu     sync.Mutex
	busy        bool
	permWaiting bool
	queue       []queued
	escCh       chan struct{}
	keyCh       chan string
	wakeCh      chan struct{}
	seq         int
}

func main() {
	f := &fake{escCh: make(chan struct{}, 16), keyCh: make(chan string, 16), wakeCh: make(chan struct{}, 16)}
	if err := f.run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fakeclaude:", err)
		os.Exit(2)
	}
}

func (f *fake) run(args []string) error {
	var settingsPath string
	f.sessionID = "fake-session"
	for _, a := range args {
		if a == "--version" {
			version := os.Getenv("FAKE_CLAUDE_VERSION")
			if version == "" {
				version = "9.9.9 (Claude Code)"
			}
			fmt.Println(version)
			return nil
		}
	}
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch args[i] {
		case "--settings":
			settingsPath = next()
		case "--session-id", "--resume", "-r":
			f.sessionID = next()
		}
	}
	f.logPath = os.Getenv("FAKE_CLAUDE_LOG")
	termios, err := unix.IoctlGetTermios(0, unix.TCGETS)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeclaude: stdin is not a TTY")
		os.Exit(2)
	}
	termios.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	termios.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	termios.Cc[unix.VMIN], termios.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(0, unix.TCSETS, termios); err != nil {
		return err
	}
	ws, _ := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ)
	cwd, _ := os.Getwd()
	f.log(map[string]any{"event": "start", "argv": args, "cwd": cwd, "env_term": os.Getenv("TERM"),
		"rows": ws.Row, "cols": ws.Col})
	if err := f.load(settingsPath); err != nil {
		return err
	}
	return f.boot()
}

func (f *fake) load(settingsPath string) error {
	if raw := os.Getenv("FAKE_CLAUDE_SCENARIO"); raw != "" {
		if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
			b, err := os.ReadFile(raw)
			if err != nil {
				return err
			}
			raw = string(b)
		}
		if err := json.Unmarshal([]byte(raw), &f.sc); err != nil {
			return fmt.Errorf("scenario: %w", err)
		}
	}
	if settingsPath != "" {
		b, err := os.ReadFile(settingsPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &f.settings); err != nil {
			return err
		}
	}
	dir := os.Getenv("CLAUDE_CODE_PROJECT_DIR_NAME")
	if dir == "" {
		dir = "workdir"
	}
	f.transcript = filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", dir, f.sessionID+".jsonl")
	return nil
}

func (f *fake) log(v map[string]any) {
	if f.logPath == "" {
		return
	}
	b, _ := json.Marshal(v)
	f.logMu.Lock()
	defer f.logMu.Unlock()
	if file, err := os.OpenFile(f.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = file.Write(append(b, '\n'))
		_ = file.Close()
	}
}

func (f *fake) emit(s string) {
	f.outMu.Lock()
	defer f.outMu.Unlock()
	_, _ = os.Stdout.WriteString(s)
}

func (f *fake) boot() error {
	in := make(chan string, 64)
	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				f.log(map[string]any{"event": "input", "data": chunk})
				in <- chunk
			}
			if err != nil {
				close(in)
				return
			}
		}
	}()
	start := time.Now()
	time.Sleep(time.Duration(f.sc.Boot.StartDelay * float64(time.Second)))
	f.emit("\x1b[1;38;5;208mClaude Code (fake)\x1b[0m\r\n")
	for _, d := range f.sc.Boot.Dialogs {
		f.emit(dialogText[d])
		if c, ok := <-in; !ok || c != keyDown {
			f.emit("exiting\r\n")
			os.Exit(1)
		}
		if c, ok := <-in; !ok || c != "\r" {
			f.emit("exiting\r\n")
			os.Exit(1)
		}
	}
	minBoot := 0.3
	if f.sc.Boot.MinSeconds != nil {
		minBoot = *f.sc.Boot.MinSeconds
	}
	ready := time.After(time.Until(start.Add(time.Duration(minBoot * float64(time.Second)))))
	spin := time.NewTicker(40 * time.Millisecond)
	defer spin.Stop()
wait:
	for {
		select {
		case <-in:
			f.emit("input before ready\r\n")
			os.Exit(1)
		case <-ready:
			if !f.sc.Boot.Hang {
				break wait
			}
			ready = nil
		case <-spin.C:
			if f.sc.Boot.Hang {
				f.emit("\x1b[2K\rLoading...")
			}
		}
	}
	if !f.sc.Boot.NoFooter {
		f.emit("\r\n" + footerText + "\r\n")
	}
	if !f.sc.Boot.NoSessionStart { // after the footer: the session may take the hook as ready, so input can follow
		f.hook("SessionStart", map[string]any{"source": "startup"})
	}
	f.inputLoop(in)
	return nil
}

// inputLoop reads key chunks forever.
func (f *fake) inputLoop(in <-chan string) {
	var box strings.Builder
	inPaste := false
	for chunk := range in {
		sawPasteEnd := false
		for i := 0; i < len(chunk); {
			rest := chunk[i:]
			switch {
			case inPaste:
				if j := strings.Index(rest, pasteEnd); j >= 0 {
					box.WriteString(rest[:j])
					f.emit("\r\n> " + rest[:j] + "\r\n")
					inPaste, sawPasteEnd = false, true
					i += j + len(pasteEnd)
				} else {
					box.WriteString(rest)
					i = len(chunk)
				}
			case strings.HasPrefix(rest, pasteStart):
				inPaste = true
				i += len(pasteStart)
			case rest == "\x1b":
				f.key("esc", &box)
				i++
			case strings.HasPrefix(rest, keyCtrlEnt):
				f.submit(&box, true)
				i += len(keyCtrlEnt)
			case strings.HasPrefix(rest, keyDown):
				i += len(keyDown)
			case rest[0] == '\r':
				if sawPasteEnd {
					box.WriteString("\n")
				} else {
					f.key("cr", &box)
				}
				i++
			case rest[0] == 0x0c:
				box.Reset()
				i++
			case rest[0] == 0x03:
				f.stateMu.Lock()
				busy := f.busy
				f.stateMu.Unlock()
				if !busy {
					os.Exit(0)
				}
				i++
			case rest[0] == '1':
				f.key("1", &box)
				i++
			default:
				i++
			}
		}
	}
}

func (f *fake) key(k string, box *strings.Builder) {
	f.stateMu.Lock()
	busy, perm := f.busy, f.permWaiting
	f.stateMu.Unlock()
	switch {
	case k == "esc" && busy:
		f.escCh <- struct{}{}
	case perm && (k == "cr" || k == "1"):
		f.keyCh <- k
	case k == "cr":
		f.submit(box, false)
	}
}

// submit takes the input box: a new turn when idle, a queued message when busy.
func (f *fake) submit(box *strings.Builder, now bool) {
	text := strings.TrimSpace(box.String())
	box.Reset()
	if text == "" {
		return
	}
	f.stateMu.Lock()
	if f.busy {
		f.queue = append(f.queue, queued{text, now})
		f.stateMu.Unlock()
		if now {
			f.wakeCh <- struct{}{}
		}
		return
	}
	f.busy = true
	f.stateMu.Unlock()
	go f.runTurn(text)
}

// --- transcript ---

func (f *fake) write(line map[string]any) {
	f.trMu.Lock()
	defer f.trMu.Unlock()
	f.seq++
	line["uuid"] = fmt.Sprintf("u-%d", f.seq)
	line["sessionId"] = f.sessionID
	line["isSidechain"] = false
	line["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	_ = os.MkdirAll(filepath.Dir(f.transcript), 0o755)
	file, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	b, _ := json.Marshal(line)
	_, _ = file.Write(append(b, '\n'))
}

func (f *fake) userLine(content any) {
	f.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
}

func (f *fake) assistantLine(block map[string]any) {
	f.write(map[string]any{"type": "assistant", "message": map[string]any{
		"id": fmt.Sprintf("msg_%d", time.Now().UnixNano()), "model": "fake-model", "role": "assistant",
		"content": []any{block},
		"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0},
	}})
}

func (f *fake) interruptLine(suffix string) {
	f.userLine([]any{map[string]any{"type": "text", "text": "[Request interrupted by user" + suffix + "]"}})
}

// --- hooks ---

func (f *fake) hook(event string, payload map[string]any) map[string]any {
	f.log(map[string]any{"event": "hook", "name": event})
	hooks, _ := f.settings["hooks"].(map[string]any)
	groups, _ := hooks[event].([]any)
	payload["hook_event_name"] = event
	payload["session_id"] = f.sessionID
	payload["transcript_path"] = f.transcript
	cwd, _ := os.Getwd()
	payload["cwd"] = cwd
	body, _ := json.Marshal(payload)
	result := map[string]any{}
	for _, g := range groups {
		list, _ := g.(map[string]any)["hooks"].([]any)
		for _, h := range list {
			spec, _ := h.(map[string]any)
			if spec["type"] != "http" {
				continue
			}
			timeout, _ := spec["timeout"].(float64)
			req, err := http.NewRequest(http.MethodPost, fmt.Sprint(spec["url"]), bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			headers, _ := spec["headers"].(map[string]any)
			for k, v := range headers {
				req.Header.Set(k, fmt.Sprint(v))
			}
			client := &http.Client{Timeout: time.Duration(timeout) * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				f.log(map[string]any{"event": "hook_error", "name": event, "err": err.Error()})
				continue
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					for k, v := range m {
						result[k] = v
					}
				}
			}
		}
	}
	return result
}

// --- turns ---

var markerRE = regexp.MustCompile(`\s*<!--\s*kagent (?:turn|message):\s*\S+?\s*-->`)

func (f *fake) pick(prompt string) turnSpec {
	for _, t := range f.sc.Turns {
		if regexp.MustCompile(t.Match).MatchString(prompt) {
			return t
		}
	}
	echo := "echo: " + strings.TrimSpace(markerRE.ReplaceAllString(prompt, ""))
	return turnSpec{Steps: []step{{Text: &echo}}}
}

// flushQueue delivers queued messages (all when boundary, else only send-now ones).
func (f *fake) flushQueue(boundary bool) {
	f.stateMu.Lock()
	var send, keep []queued
	for _, q := range f.queue {
		if boundary || q.now {
			send = append(send, q)
		} else {
			keep = append(keep, q)
		}
	}
	f.queue = keep
	f.stateMu.Unlock()
	for _, q := range send {
		f.write(map[string]any{"type": "attachment", "attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt",
			"prompt": "<pasted_content id=\"1\">\n" + q.text + "\n</pasted_content>",
		}})
	}
}

// interrupted reports whether an ESC that is not ignored arrived.
type escState struct{ ignore int }

func (e *escState) hit() bool {
	if e.ignore > 0 {
		e.ignore--
		return false
	}
	return true
}

// nap sleeps d; false when interrupted by a (non-ignored) ESC.
func (f *fake) nap(d time.Duration, esc *escState) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return true
		case <-f.escCh:
			if esc.hit() {
				return false
			}
		case <-f.wakeCh:
			f.flushQueue(false)
		}
	}
}

// runTurn runs prompt, then each text still queued when a turn ends as a turn of its own.
func (f *fake) runTurn(prompt string) {
	for prompt != "" {
		prompt = f.runOne(prompt)
	}
}

// runOne runs one turn and returns the next queued text ("" when none; the fake is idle then).
func (f *fake) runOne(prompt string) string {
	spec := f.pick(prompt)
	f.log(map[string]any{"event": "turn", "prompt": prompt})
	for drained := false; !drained; { // an ESC left over from the previous turn must not hit this one
		select {
		case <-f.escCh:
		default:
			drained = true
		}
	}
	esc := &escState{ignore: spec.IgnoreEsc}
	f.userLine(prompt)
	f.hook("UserPromptSubmit", map[string]any{"prompt": prompt})
	last := ""
	interrupted := false
steps:
	for i, s := range spec.Steps {
		select {
		case <-f.escCh:
			if esc.hit() {
				interrupted = true
				f.interruptLine("")
				break steps
			}
		default:
		}
		switch {
		case s.Exit != nil:
			os.Exit(*s.Exit)
		case s.Print != nil:
			f.emit(*s.Print)
		case s.Text != nil:
			last = *s.Text
			f.assistantLine(map[string]any{"type": "text", "text": last})
			f.emit("\r\n\u25cf " + last + "\r\n")
		case s.Thinking != nil:
			f.assistantLine(map[string]any{"type": "thinking", "thinking": *s.Thinking})
		case s.Tool != "":
			if f.tool(s, i, esc) {
				interrupted = true
				break steps
			}
		case s.Sleep != nil:
			if !f.nap(time.Duration(*s.Sleep*float64(time.Second)), esc) {
				interrupted = true
				f.interruptLine("")
				break steps
			}
		}
	}
	if !interrupted && !spec.NoStop {
		f.hook("Stop", map[string]any{"last_assistant_message": last, "stop_hook_active": false})
		f.write(map[string]any{"type": "system", "subtype": "stop_hook_summary", "hookCount": 1})
	}
	f.emit("\r\n" + footerText + "\r\n")
	f.stateMu.Lock()
	defer f.stateMu.Unlock()
	if spec.DropQueue {
		f.queue = nil
	}
	if len(f.queue) == 0 {
		f.busy = false
		return ""
	}
	next := f.queue[0].text
	f.queue = f.queue[1:]
	return next
}

// tool runs one tool step; true when an ESC interrupted the turn.
func (f *fake) tool(s step, n int, esc *escState) bool {
	id := fmt.Sprintf("toolu_%d", n+1)
	input := s.Input
	if input == nil {
		input = map[string]any{}
	}
	f.assistantLine(map[string]any{"type": "tool_use", "id": id, "name": s.Tool, "input": input})
	pre := f.hook("PreToolUse", map[string]any{"tool_name": s.Tool, "tool_input": input, "tool_use_id": id})
	decision, reason := "", ""
	if out, ok := pre["hookSpecificOutput"].(map[string]any); ok {
		decision, _ = out["permissionDecision"].(string)
		reason, _ = out["permissionDecisionReason"].(string)
		if updated, ok := out["updatedInput"].(map[string]any); ok && decision == "allow" {
			input = updated
		}
	}
	f.log(map[string]any{"event": "pretool", "tool": s.Tool, "decision": decision, "input": input})
	result, failed := s.Result, s.Fail
	if decision == "deny" {
		result, failed = "Hook denied this tool: "+reason, true
	} else {
		if s.Permission || decision == "ask" {
			if f.permission() == "esc" {
				f.interruptLine(" for tool use")
				return true
			}
		}
		if s.Sleep != nil && !f.nap(time.Duration(*s.Sleep*float64(time.Second)), esc) {
			f.interruptLine("")
			return true
		}
	}
	if s.EchoInput && decision != "deny" {
		b, _ := json.Marshal(input)
		result = string(b)
	}
	f.userLine([]any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": result, "is_error": failed}})
	event, key := "PostToolUse", "tool_response"
	if failed {
		event, key = "PostToolUseFailure", "error"
	}
	f.hook(event, map[string]any{"tool_name": s.Tool, "tool_input": input, "tool_use_id": id, key: result})
	f.flushQueue(true)
	return false
}

// permission draws the permission prompt and waits for a key: "cr" or "esc".
func (f *fake) permission() string {
	f.stateMu.Lock()
	f.permWaiting = true
	f.stateMu.Unlock()
	f.emit("\r\nDo you want to proceed?\r\n \u276f 1. Yes\r\n   2. No\r\nEsc to cancel \u00b7 Tab to amend\r\n")
	defer func() {
		f.stateMu.Lock()
		f.permWaiting = false
		f.stateMu.Unlock()
	}()
	select {
	case <-f.keyCh:
		return "cr"
	case <-f.escCh:
		return "esc"
	}
}
