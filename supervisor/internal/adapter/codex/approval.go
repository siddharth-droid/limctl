package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/guard"
)

// approvalRequest describes a server-initiated JSON-RPC request. processKey distinguishes app-server
// processes, because JSON-RPC ids restart in each one.
func approvalRequest(sessionID, processKey string, id any, method string, params, reqContext map[string]any) approval.Request {
	str := func(k string) string { s, _ := params[k].(string); return s }
	idJSON, _ := json.Marshal(id)
	r := approval.Request{
		SupervisorSessionID: sessionID, Provider: "codex", Key: processKey + ":" + string(idJSON), Method: method,
		ActionType: approval.ActionUnknown, ProviderSessionID: str("threadId"), ProviderTurnID: str("turnId"),
		ItemID: str("itemId"), ApprovalID: str("approvalId"), Params: params, Context: reqContext,
	}
	switch method {
	case "item/commandExecution/requestApproval":
		r.ActionType, r.Approvable = approval.ActionCommand, true
	case "item/fileChange/requestApproval":
		r.ActionType, r.Approvable = approval.ActionFileChange, true
	case "execCommandApproval":
		r.ActionType = approval.ActionCommand
	case "applyPatchApproval":
		r.ActionType = approval.ActionFileChange
	case "item/permissions/requestApproval":
		r.ActionType = approval.ActionPermissions
	case "item/tool/requestUserInput", "mcpServer/elicitation/request":
		r.ActionType = approval.ActionUserInput
	}
	if d, err := approval.Digest(sessionID, r.Key, method, params, reqContext); err == nil {
		r.Digest = d // left empty on failure, which can never match a grant
	}
	if r.Approvable {
		if _, err := approval.Describe(r); err != nil {
			r.Unrepresentable = err.Error()
		}
	}
	return r
}

// approvalResponse builds the reply. Shapes follow the 0.177.3 schema. Approvals are always for the
// single request, never for the session or as a policy amendment. A method without a known way to say
// no gets a JSON-RPC error.
func approvalResponse(id any, method string, allow bool) map[string]any {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		decision := "decline"
		if allow {
			decision = "accept"
		}
		msg["result"] = map[string]any{"decision": decision}
	case "execCommandApproval", "applyPatchApproval":
		msg["result"] = map[string]any{"decision": "abort"}
	case "item/permissions/requestApproval":
		msg["result"] = map[string]any{"permissions": map[string]any{}, "scope": "turn"}
	case "mcpServer/elicitation/request":
		msg["result"] = map[string]any{"action": "decline"}
	default:
		msg["error"] = map[string]any{"code": -32601, "message": fmt.Sprintf("%.80s is not supported by this client", method)}
	}
	return msg
}

// protect applies limctl's own rules to a proposed file change. Codex asks for one approval for a whole set of
// changes, so one file that may not change is enough to refuse the set, and so is anything about it that
// cannot be determined. A person is not asked: a protected file is easy to miss among others.
func protect(r *approval.Request, root string) {
	changes := r.Context["changes"]
	check := func() string {
		paths, created, why := affected(changes)
		if why != "" {
			return why
		}
		if why := guard.Set(root, paths); why != "" {
			return why
		}
		for _, p := range created {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				return "it says that it creates a file, but would replace one that exists"
			}
		}
		return ""
	}
	if r.Forbidden = check(); r.Forbidden != "" {
		return
	}
	paths, _, _ := affected(changes)
	look := func() (out []os.FileInfo) {
		for _, p := range paths {
			fi, _ := os.Lstat(p)
			out = append(out, fi)
		}
		return out
	}
	asked := look()
	r.Recheck = func() string {
		if why := check(); why != "" {
			return why
		}
		same := func(a, b os.FileInfo) bool {
			return a == nil && b == nil || a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
		}
		if !slices.EqualFunc(asked, look(), same) {
			return "a file changed after the request was made"
		}
		return ""
	}
}

// affected lists every path that a set of changes touches, and those it says are new. The shape is that of
// Codex 0.177.3; anything else could mean something this code does not know.
func affected(changes any) (paths, created []string, why string) {
	const unknown = "the files it would change cannot be determined"
	list, ok := changes.([]any)
	if !ok || len(list) == 0 {
		return nil, nil, unknown
	}
	for _, c := range list {
		m, _ := c.(map[string]any)
		kind, _ := m["kind"].(map[string]any)
		path, _ := m["path"].(string)
		if path == "" || !only(m, "path", "kind", "diff") || !only(kind, "type", "move_path") {
			return nil, nil, unknown
		}
		paths = append(paths, path)
		move := kind["move_path"]
		switch kind["type"] {
		case "add":
			created = append(created, path)
		case "delete", "update":
		default:
			return nil, nil, unknown
		}
		if move == nil {
			continue
		}
		to, ok := move.(string)
		if !ok || to == "" || kind["type"] != "update" {
			return nil, nil, unknown
		}
		paths = append(paths, to)
		if to != path {
			created = append(created, to)
		}
	}
	return paths, created, ""
}

func only(m map[string]any, keys ...string) bool {
	for k := range m {
		if !slices.Contains(keys, k) {
			return false
		}
	}
	return m != nil
}

// openedAs checks what Codex says it applied to a thread. A thread that is resumed was perhaps created with
// other settings, and the user's own settings can name an automatic reviewer that would approve instead of a
// person.
func openedAs(result map[string]any, sandbox string) error {
	want := map[string]string{"read-only": "readOnly", "workspace-write": "workspaceWrite"}[sandbox]
	got, _ := result["sandbox"].(map[string]any)
	if want == "" || got["type"] != want || got["networkAccess"] != nil && got["networkAccess"] != false {
		return fmt.Errorf("Codex did not confirm the %s sandbox, so nothing was started", sandbox)
	}
	if result["approvalPolicy"] != "on-request" || !reflect.DeepEqual(result["approvalsReviewer"], "user") {
		return fmt.Errorf("Codex did not confirm that a person decides about its requests, so nothing was started")
	}
	return nil
}

// overrides are the settings of a thread that come before the user's own. What the user allows Codex to do
// when they run it themselves is not allowed here: servers, hooks and plugins run outside Codex's sandbox, and
// some of them without a request.
func overrides(workspace string, config map[string]any) map[string]any {
	off := map[string]any{}
	servers, _ := config["mcp_servers"].(map[string]any)
	for name := range servers {
		off[name] = map[string]any{"enabled": false}
	}
	return map[string]any{
		"projects": untrusted(workspace), "mcp_servers": off, "approvals_reviewer": "user",
		"features": map[string]any{"hooks": false, "plugins": false, "apps": false},
	}
}
