// Package codexlimits asks a Codex app-server for the limits of the account it is signed in with. It holds no
// operating-system code, so the supervisor in Linux and the helper on Windows ask in the same way.
package codexlimits

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/schema"
)

// Args starts an app-server that talks over stdin and stdout only, and keeps it from downloading Codex's plugin
// collection into its home, which it otherwise does by itself. They hold for this one process: the user's
// Codex settings stay as they are.
var Args = []string{"--disable", "plugins", "--disable", "remote_plugin", "app-server", "--listen", "stdio://"}

// Answer is what one Codex said.
type Answer struct {
	Quota *schema.QuotaPayload `json:"quota,omitempty"`
	// Account is a digest of the account Codex named, or empty when it named none. Equal digests are the same account.
	Account string `json:"account,omitempty"`
	Problem string `json:"problem,omitempty"` // why there are no limits, for a person
}

var (
	ErrSignedOut = errors.New("Codex is not signed in; run `codex login`")
	// ErrSilent means that the program ended before it said anything, as one does that does not know Args.
	ErrSilent = errors.New("Codex ended without answering. It may be damaged, or too old: agctl was tested with versions 0.177.3 and 0.179.0")
	errOld    = errors.New("this version of Codex cannot report its limits; update Codex")
)

// personal are the plans of single persons. Codex has many names for those of organisations and adds new ones, so
// everything else is refused.
var personal = map[string]bool{"free": true, "go": true, "plus": true, "pro": true, "prolite": true, "promax": true}

// AccountProblem explains why the signed-in account must not be used, or returns nil.
func AccountProblem(result map[string]any) error {
	acct, _ := result["account"].(map[string]any)
	if _, present := result["account"]; present && acct == nil && result["requiresOpenaiAuth"] != false {
		return ErrSignedOut
	}
	if plan, _ := acct["planType"].(string); acct["type"] == "chatgpt" && !personal[plan] {
		return errors.New("Codex is signed in with a workplace account (Business, Enterprise or another organisation), or with a plan agctl does not know. This alpha does not support those")
	}
	return nil
}

var unknownMethod = regexp.MustCompile(`(?i)unknown variant|method not found`)

// Ask reads the limits. It opens no thread and starts no turn, so no model runs. It returns when Codex has answered
// or in is closed; ending the program is up to the caller.
func Ask(in io.Reader, out io.Writer, profileID string) (Answer, error) {
	mapper := replay.NewCodexRPCMapper(replay.ReplayContext{AccountProfileID: profileID})
	send := json.NewEncoder(out)
	call := func(id int, method string, params map[string]any) {
		_ = send.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	}
	call(1, "initialize", map[string]any{"clientInfo": map[string]any{"name": "agctl", "version": "0.4.1"}})
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, 4<<20)
	account, answered := map[string]any{}, false
	for lines.Scan() {
		var msg map[string]any
		if json.Unmarshal(lines.Bytes(), &msg) != nil || msg["method"] != nil {
			continue
		}
		answered = true
		if e, _ := msg["error"].(map[string]any); msg["error"] != nil {
			text, _ := e["message"].(string)
			if code, _ := e["code"].(float64); code == -32601 || unknownMethod.MatchString(text) {
				return Answer{}, errOld
			}
			return Answer{}, errors.New("Codex refused to report its limits. Its own /status may say why")
		}
		result, _ := msg["result"].(map[string]any)
		switch id, _ := msg["id"].(float64); id {
		case 1:
			_ = send.Encode(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
			mapper.MapServerMessage(msg, time.Now())
			call(2, "account/read", map[string]any{})
		case 2:
			if err := AccountProblem(result); err != nil {
				return Answer{}, err
			}
			mapper.MapServerMessage(msg, time.Now())
			account = result
			call(3, "account/rateLimits/read", map[string]any{})
		case 3:
			for _, ev := range mapper.MapServerMessage(msg, time.Now()) {
				if ev.Quota != nil {
					return Answer{Quota: ev.Quota, Account: digest(account, result)}, nil
				}
			}
			return Answer{}, errors.New("Codex reported no limits. An account that pays by use, such as an API key, has none")
		}
	}
	if !answered {
		return Answer{}, ErrSilent
	}
	return Answer{}, errors.New("Codex ended without reporting its limits")
}

// digest names the account by what Codex says about it. If its two answers disagree, or it names none, the account
// is unknown. The address of the user is no proof: one can belong to several accounts.
func digest(account, limits map[string]any) string {
	routing, _ := account["workspaceRouting"].(map[string]any)
	id, _ := routing["chatgptAccountId"].(string)
	other, _ := limits["accountId"].(string)
	if id == "" {
		id = other
	}
	if id == "" || other != "" && other != id {
		return ""
	}
	user, _ := account["userId"].(string)
	return redact.OpaqueProfileID("codex-account", id+"\n"+user)
}
