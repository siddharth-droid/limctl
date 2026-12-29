package ipc

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agent-supervisor/internal/redact"
)

const (
	// MaxMessageBytes bounds incoming Unix socket hook payloads to prevent memory exhaustion.
	MaxMessageBytes = 256 * 1024
	// DefaultConnTimeout bounds read/write duration on each hook connection.
	DefaultConnTimeout = 2 * time.Second
	// persistTimeout bounds handling of an event once it has been received and validated. It is
	// deliberately independent of the connection deadline: how long a hook client waits for its
	// acknowledgement must not decide whether an event we already hold is stored or lost.
	persistTimeout = 30 * time.Second
)

// ErrAckTimeout means the supervisor did not acknowledge in time. If the event was delivered it is
// still being processed; resending is safe because ingestion is deduplicated.
var ErrAckTimeout = errors.New("supervisor acknowledgement timed out")

// HookEnvelope is the bounded JSON frame sent by `agctl hook` over the private Unix domain socket.
type HookEnvelope struct {
	Token               string         `json:"token"`
	SupervisorSessionID string         `json:"supervisor_session_id"`
	EventName           string         `json:"event_name"`
	OccurredAtUTC       string         `json:"occurred_at_utc"`
	PID                 int            `json:"pid"`
	Payload             map[string]any `json:"payload"`
	// Gate asks for a decision before a tool runs. ToolInput is then its exact input; it is not redacted,
	// and must not be stored.
	Gate      bool            `json:"gate,omitempty"`
	ToolInput json.RawMessage `json:"tool_input,omitempty"`
	// Run asks the supervisor to have ToolInput approved and then to run it itself. The connection stays
	// open meanwhile; closing it withdraws the request.
	Run bool `json:"run,omitempty"`
}

// RunResult is the outcome of a Run request, as the agent should see it.
type RunResult struct {
	Text   string `json:"text"`
	Failed bool   `json:"failed"`
}

// RunHandler has a command approved and runs it. ctx ends when the caller goes away.
type RunHandler func(ctx context.Context, env HookEnvelope) RunResult

// Decision answers a gate request.
type Decision string

const (
	Allow Decision = "allow"
	Deny  Decision = "deny"
	Defer Decision = "defer" // no opinion: the provider's own rules apply
)

// HookResponse is returned to the hook client so it knows ingestion succeeded.
type HookResponse struct {
	OK       bool       `json:"ok"`
	Error    string     `json:"error,omitempty"`
	Decision Decision   `json:"decision,omitempty"`
	Reason   string     `json:"reason,omitempty"`
	Result   *RunResult `json:"result,omitempty"`
}

// HookHandler processes a validated, pre-redacted HookEnvelope inside the supervisor process.
type HookHandler func(ctx context.Context, env HookEnvelope) error

// GateHandler decides whether a tool may run. It may wait for a person.
type GateHandler func(ctx context.Context, env HookEnvelope) (Decision, string)

// Server listens on a private 0700-directory / 0600-mode Unix domain socket and validates
// incoming hook frames against registered managed sessions and a per-run secret token.
// Note: Unix socket permissions and per-run tokens provide local hygiene and attribution validation,
// NOT a complete kernel security boundary against same-UID processes.
type Server struct {
	dirPath    string
	socketPath string
	token      string
	ln         net.Listener
	handler    HookHandler
	gate       GateHandler // nil: every gate request is denied
	run        RunHandler  // nil: nothing is ever run
	ctx        context.Context
	cancel     context.CancelFunc

	mu              sync.RWMutex
	allowedSessions map[string]bool
	closed          bool
	wg              sync.WaitGroup
	connTimeout     time.Duration
}

// NewServer creates a private 0700 socket directory, binds a 0600 Unix socket, and starts accepting connections.
func NewServer(baseDir string, handler HookHandler) (*Server, error) {
	return newServer(baseDir, handler, DefaultConnTimeout)
}

// SetGate installs the gate handler. Call it before any session starts.
func (s *Server) SetGate(g GateHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = g
}

// SetRun installs the handler that runs commands.
func (s *Server) SetRun(r RunHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = r
}

func newServer(baseDir string, handler HookHandler, connTimeout time.Duration) (*Server, error) {
	if handler == nil {
		return nil, errors.New("ipc handler is required")
	}
	tokBytes := make([]byte, 16)
	if _, err := rand.Read(tokBytes); err != nil {
		return nil, fmt.Errorf("generate ipc token: %w", err)
	}
	token := hex.EncodeToString(tokBytes)

	dirPath := filepath.Join(baseDir, "ipc-"+token[:8])
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		return nil, fmt.Errorf("create ipc dir: %w", err)
	}
	if err := os.Chmod(dirPath, 0o700); err != nil {
		return nil, fmt.Errorf("chmod ipc dir: %w", err)
	}

	socketPath := filepath.Join(dirPath, "hooks.sock")
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(dirPath)
		return nil, fmt.Errorf("listen unix socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(dirPath)
		return nil, fmt.Errorf("chmod unix socket: %w", err)
	}

	s := &Server{
		dirPath:         dirPath,
		socketPath:      socketPath,
		token:           token,
		ln:              ln,
		handler:         handler,
		allowedSessions: make(map[string]bool),
		connTimeout:     connTimeout,
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *Server) SocketPath() string { return s.socketPath }
func (s *Server) Token() string      { return s.token }

// RegisterSession authorizes a managed supervisor session ID to submit hooks over this socket.
func (s *Server) RegisterSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowedSessions[sessionID] = true
}

func (s *Server) isAllowedSession(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allowedSessions[sessionID]
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.RLock()
			closed := s.closed
			s.mu.RUnlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleConn(c)
		}(conn)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(s.connTimeout))

	// Read up to MaxMessageBytes + 1 to explicitly detect oversized payloads. A message ends with a newline,
	// or with the end of the caller's stream; JSON never contains a raw newline.
	raw, err := bufio.NewReader(io.LimitReader(conn, MaxMessageBytes+1)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		s.writeResp(conn, HookResponse{OK: false, Error: "read error"})
		return
	}
	if len(raw) > MaxMessageBytes {
		s.writeResp(conn, HookResponse{OK: false, Error: "payload exceeds max size"})
		return
	}

	var env HookEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		s.writeResp(conn, HookResponse{OK: false, Error: "invalid json"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(env.Token), []byte(s.token)) != 1 {
		s.writeResp(conn, HookResponse{OK: false, Error: "unauthorized token"})
		return
	}
	if !s.isAllowedSession(env.SupervisorSessionID) {
		s.writeResp(conn, HookResponse{OK: false, Error: "unknown or unmanaged session"})
		return
	}
	if env.EventName == "" {
		s.writeResp(conn, HookResponse{OK: false, Error: "missing event_name"})
		return
	}

	if env.Gate {
		s.mu.RLock()
		gate := s.gate
		s.mu.RUnlock()
		resp := HookResponse{OK: true, Decision: Deny, Reason: "approvals are not available"}
		if gate != nil {
			_ = conn.SetDeadline(time.Time{}) // the handler bounds how long a person may take
			resp.Decision, resp.Reason = gate(s.ctx, env)
		}
		s.writeResp(conn, resp)
		return
	}

	if env.Run {
		s.mu.RLock()
		run := s.run
		s.mu.RUnlock()
		resp := HookResponse{OK: true, Result: &RunResult{Text: "Commands are not available.", Failed: true}}
		if run != nil {
			_ = conn.SetDeadline(time.Time{}) // the handler bounds how long this may take
			ctx, cancel := context.WithCancel(s.ctx)
			defer cancel()
			go func() {
				_, _ = conn.Read(make([]byte, 1)) // returns only when the caller goes away
				cancel()
			}()
			r := run(ctx, env)
			resp.Result = &r
		}
		s.writeResp(conn, resp)
		return
	}

	// Pre-redaction before passing envelope to supervisor handler.
	env.Payload = redact.Map(env.Payload)
	ctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
	defer cancel()
	if err := s.handler(ctx, env); err != nil {
		s.writeResp(conn, HookResponse{OK: false, Error: redact.String(err.Error())})
		return
	}
	s.writeResp(conn, HookResponse{OK: true})
}

func (s *Server) writeResp(conn net.Conn, resp HookResponse) {
	b, _ := json.Marshal(resp)
	_ = conn.SetWriteDeadline(time.Now().Add(s.connTimeout))
	_, _ = conn.Write(append(b, '\n'))
}

// Close stops accepting new connections, waits for all in-flight hook handlers to drain cleanly,
// and removes the run-specific socket directory.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()

	err := s.ln.Close()
	s.wg.Wait()
	_ = os.RemoveAll(s.dirPath)
	return err
}

// SendHookEvent transmits a redacted HookEnvelope to the supervisor Unix socket with bounded timeouts.
func SendHookEvent(socketPath string, env HookEnvelope, timeout time.Duration) error {
	_, err := send(socketPath, env, timeout)
	return err
}

// AskGate waits for a decision about a tool call. Any error means there is none.
func AskGate(socketPath string, env HookEnvelope, timeout time.Duration) (Decision, string, error) {
	env.Gate = true
	resp, err := send(socketPath, env, timeout)
	return resp.Decision, resp.Reason, err
}

// AskRun has the supervisor run a command, and waits. Cancelling ctx withdraws the request.
func AskRun(ctx context.Context, socketPath string, env HookEnvelope) (RunResult, error) {
	env.Run = true
	raw, err := json.Marshal(env)
	if err != nil {
		return RunResult{}, err
	}
	if len(raw) >= MaxMessageBytes {
		return RunResult{}, errors.New("the command is too long")
	}
	conn, err := (&net.Dialer{Timeout: DefaultConnTimeout}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return RunResult{}, errors.New("the supervisor is not running")
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return RunResult{}, errors.New("the supervisor did not accept the command")
	}
	line, err := bufio.NewReader(io.LimitReader(conn, maxRunReply)).ReadBytes('\n')
	var resp HookResponse
	if err != nil || json.Unmarshal(line, &resp) != nil || !resp.OK || resp.Result == nil {
		return RunResult{}, errors.New("the supervisor stopped before the command finished")
	}
	return *resp.Result, nil
}

const maxRunReply = 1 << 20

func send(socketPath string, env HookEnvelope, timeout time.Duration) (HookResponse, error) {
	var none HookResponse
	if timeout <= 0 {
		timeout = DefaultConnTimeout
	}
	// Check the size before redacting: redaction is the expensive step.
	raw, err := json.Marshal(env)
	if err == nil && len(raw) <= MaxMessageBytes {
		env.Payload = redact.Map(env.Payload)
		raw, err = json.Marshal(env)
	}
	if err != nil {
		return none, err
	}
	if len(raw) > MaxMessageBytes {
		return none, fmt.Errorf("hook payload size %d exceeds limit %d", len(raw), MaxMessageBytes)
	}

	conn, err := net.DialTimeout("unix", socketPath, timeout)
	if err != nil {
		return none, fmt.Errorf("dial unix socket: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if _, err := conn.Write(raw); err != nil {
		return none, fmt.Errorf("write hook payload: %w", err)
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}

	line, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadBytes('\n')
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return none, ErrAckTimeout
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return none, fmt.Errorf("read hook response: %w", err)
	}
	var resp HookResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return none, fmt.Errorf("decode hook response: %w", err)
	}
	if !resp.OK {
		return none, fmt.Errorf("supervisor rejected hook: %s", resp.Error)
	}
	return resp, nil
}
