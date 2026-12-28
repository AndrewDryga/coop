// Package taskmcp is the coop-owned MCP server an in-box agent reaches its task queue through.
// It speaks newline-delimited JSON-RPC 2.0 (initialize, tools/list, tools/call) over any
// io.ReadWriter — hand-rolled like internal/acpproxy, no SDK — and exposes ten typed task tools
// (twelve in an interactive session) over internal/tasks, so the box never needs the coop binary, a
// docker socket, or a network route to change task state.
//
// The host supplies the queues and assignment. A loop worker can read the queues
// and edit its assigned task. Ordering another task requires a separate lease.
// Interactive sessions follow claim rules. The host checks the assigned commit
// before completion and audits it again after exit.
package taskmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/tasks"
)

const (
	// ServerName is the reserved MCP server name every provider projection sees; operator config
	// cannot shadow it (mcp.BindTaskTools).
	ServerName = mcp.TaskToolsServer

	// maxFrameBytes bounds one JSON-RPC line, matching mcp.go's 4 MiB cap on a config it reads.
	// A larger frame is refused as a parse error and skipped; the session goes on.
	maxFrameBytes = 4 << 20

	protocolVersion = "2025-06-18"
	serverVersion   = "1"
)

// supportedProtocolVersions are the MCP revisions this server answers; a client's own revision is
// echoed back when it is one of them, so no client is told to speak a newer wire than it offered.
var supportedProtocolVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, protocolVersion: true}

// Authority is everything the server may act on, assembled by the host process that owns the
// queue. Nothing here is read from the environment or a config file.
type Authority struct {
	// Workspace is the absolute folder the box mounts: the repository, or a fork's workspace. The
	// box cannot replace this folder, only what is inside it, so the tools walk from it to every
	// queue and to the proposal outbox without following a link. A box that swaps a folder on the
	// way, such as a fork's assignment folder, a subproject, .agent or a state folder, for a link to
	// another project's tasks gets a refusal instead of that project's tasks.
	Workspace string
	// QueueRoots are the absolute task queue roots the tools reach — every task in them. Each lies
	// inside Workspace.
	QueueRoots []string
	// Assigned is the task the launching iteration already leases host-side (the loop's
	// AssignLoopTaskExcept). Mutations on it run under that lease; the server never takes a second
	// one on the same id. Empty when nothing is assigned: then every mutation leases for itself.
	Assigned string
	// AssignedRoot identifies the exact leased queue in a multi-project workspace.
	// Single-queue callers may omit it.
	AssignedRoot string
	// CheckAssignment compares the current folders with the loop's open handles.
	// A standalone channel probe has no loop lease.
	CheckAssignment func(root, id, state string) error
	// OutputLease is set only for built-in loop workers. It owns the open
	// directories a private launch can publish evidence to.
	OutputLease *tasks.TaskLease
	// ValidateAssignedCompletion checks the launching iteration's immutable commit boundary
	// before the assigned folder moves. It gives the live agent a chance to repair a missing
	// commit; the host's complete post-exit audit still decides whether completion is accepted.
	// Nil for standalone task-channel probes with no Git completion contract.
	ValidateAssignedCompletion func(CompletionClaim) error
	// WaitBase reads the commit the assigned task's tasks_wait starts from, before the task moves.
	// The server keeps it (AssignedWaitBase), so the loop's post-exit audit refuses only what was
	// committed after the wait. An error refuses the wait with nothing changed. Nil for task-channel
	// probes with no Git contract, which check the history HEAD reaches.
	WaitBase func() (string, error)
	// BlockHead reads the commit HEAD names when the assigned task blocks, before it moves. The server
	// keeps it (AssignedBlockHead), so the loop counts only a commit made before the block as the
	// work the worker blocked on (tasks.RecordCommittedBlock). An error keeps nothing and blocks the
	// task all the same. Nil for task-channel probes with no Git contract.
	BlockHead func() (string, error)
	// ProposalOutbox, when set, is where tasks_propose writes validated proposals instead of
	// creating queue folders: a fork's one-task projection has no canonical todo/backlog, so the
	// host imports the outbox when the fork lands (tasks.ImportForkProposals). It lies inside
	// Workspace.
	ProposalOutbox string
	// RequestSecret records that the agent's work needs a secret the project lists, for the person
	// to answer on the host, and returns how far their answer has come. The host binds the project
	// and the task; the agent supplies only the name and one line of reason. It grants nothing.
	// Nil where no person can be asked, and the tool then refuses.
	RequestSecret func(name, reason string) (string, error)
	// Owner identifies the leases the server takes on tasks other than Assigned.
	Owner tasks.TaskLeaseOwner
	// Session, when set, makes this the server of an interactive session — an editor's `coop acp`
	// box or a `coop <agent>` box — rather than a loop iteration: nothing is assigned, the agent
	// claims and releases its own tasks (tasks_claim, tasks_release), and those claims bind to this
	// actor, the host process serving the session, so they end with it.
	Session *tasks.ClaimActor
}

// CompletionClaim tells the host whether normal implementation work or an explicit no-change
// conclusion is being completed. The host still validates Git and task authority after exit.
type CompletionClaim struct {
	Outcome  string
	Reason   string
	Evidence string
}

func (c CompletionClaim) NoChange() bool { return c.Outcome != "implemented" }

// Server serves task tools for one Authority to any number of sessions.
type Server struct {
	authority             Authority
	outputs               *tasks.TaskOutputs
	sessionFiles          *sessionFiles
	privateRepo           string
	folderSession         bool
	sessionClose          func(tasks.SessionCompletion) error
	sessionGuard          func() ([]json.RawMessage, func(), error)
	pending               map[string]bool
	refresh, showProposal func(string) error
	// mu serializes tool execution across sessions: the lead and its peers share one queue, and
	// every mutation is a read-check-write on the filesystem.
	mu              sync.Mutex
	retired         bool
	terminalRefusal AssignedTerminalRefusal
	waitBase        string
	blockHead       string
}

// AssignedTerminalRefusal is the latest tasks_complete or tasks_block refusal for the task this
// server was created to run. The loop can return it to the same provider session if the provider
// exits instead of repairing the terminal action in place.
type AssignedTerminalRefusal struct {
	Action string
	Detail string
}

// LatestAssignedTerminalRefusal returns the last rejected terminal action for the assigned task.
func (s *Server) LatestAssignedTerminalRefusal() (AssignedTerminalRefusal, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminalRefusal, s.terminalRefusal.Detail != ""
}

// AssignedWaitBase is the commit the assigned task's first accepted tasks_wait started from, or ""
// when the task did not wait through the tool. A later wait cannot move it past commits made since.
func (s *Server) AssignedWaitBase() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitBase
}

// AssignedBlockHead is the commit HEAD named when tasks_block moved the assigned task to blocked, or
// "" when the tool did not block it or could not read HEAD then.
func (s *Server) AssignedBlockHead() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blockHead
}

// New validates the authority and returns a server for it.
func New(authority Authority) (*Server, error) {
	if len(authority.QueueRoots) == 0 {
		return nil, errors.New("task tools need at least one queue root")
	}
	if !filepath.IsAbs(authority.Workspace) {
		return nil, errors.New("task tools need the absolute workspace folder the box mounts")
	}
	if session := authority.Session; session != nil {
		if authority.Assigned != "" || authority.ProposalOutbox != "" {
			return nil, errors.New("an interactive session's task tools take no assigned task and no fork outbox")
		}
		if !session.Bound() {
			return nil, errors.New("an interactive session's task tools need the process its claims bind to")
		}
	}
	if authority.Assigned != "" {
		if authority.AssignedRoot == "" && len(authority.QueueRoots) == 1 {
			authority.AssignedRoot = authority.QueueRoots[0]
		}
		if !slices.Contains(authority.QueueRoots, authority.AssignedRoot) {
			return nil, errors.New("the assigned task needs its leased queue root")
		}
	} else if authority.AssignedRoot != "" {
		return nil, errors.New("a leased queue root needs an assigned task")
	}
	paths := slices.Clone(authority.QueueRoots)
	if authority.ProposalOutbox != "" {
		paths = append(paths, authority.ProposalOutbox)
	}
	for _, path := range paths {
		// Only a folder inside the workspace can be opened from it.
		if rel, err := filepath.Rel(authority.Workspace, path); err != nil || !filepath.IsAbs(path) || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("task tools reach only folders inside the workspace %s, not %q", authority.Workspace, path)
		}
	}
	if authority.OutputLease != nil {
		if authority.ProposalOutbox != "" && authority.ProposalOutbox != filepath.Join(filepath.Dir(authority.AssignedRoot), "proposals") {
			return nil, errors.New("a fork worker needs the proposal outbox beside its leased queue")
		}
		authority.CheckAssignment = authority.OutputLease.CheckAssignment
		if err := authority.CheckAssignment(authority.AssignedRoot, authority.Assigned, tasks.StateInProgress); err != nil {
			return nil, err
		}
		if err := authority.OutputLease.PrepareQueueMounts(authority.Workspace, authority.QueueRoots); err != nil {
			return nil, err
		}
	}
	return &Server{authority: authority}, nil
}

// WorkerQueues is a host-only description of the assignment. Nothing supplied
// in a tool call can choose a mount or activate the private output channel.
func (s *Server) WorkerQueues() (roots []string, root, id, outbox string) {
	a := s.authority
	if a.OutputLease == nil {
		return nil, "", "", ""
	}
	return slices.Clone(a.QueueRoots), a.AssignedRoot, a.Assigned, a.ProposalOutbox
}

// StartOutputs attaches one launch at a time. A terminal correction can use
// the same server only after the previous box and all its writers have exited.
func (s *Server) StartOutputs(dir string, check, refresh, showProposal func(string) error) (func() error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.authority.OutputLease
	if s.retired || lease == nil || s.outputs != nil {
		return nil, errors.New("task output session is unavailable")
	}
	out, err := lease.PrepareOutputs(dir, check)
	if err != nil {
		return nil, err
	}
	s.outputs, s.refresh, s.showProposal = out, refresh, showProposal
	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.outputs != out {
			return errors.New("task output session changed")
		}
		s.outputs, s.refresh, s.showProposal = nil, nil, nil
		defer out.Seal()
		if s.retired {
			return errors.New("task session ended before its outputs were saved")
		}
		return out.Flush()
	}, nil
}

// Only this server's own successful move can seal a saved draft. A change
// observed on another call may be an external move with unsaved work.
func (s *Server) movedOutputs(state string) {
	a := s.authority
	if s.outputs != nil && a.CheckAssignment(a.AssignedRoot, a.Assigned, state) == nil {
		s.outputs.Seal()
	}
}

func (s *Server) saveOutputs(completing bool) *toolResult {
	if s.outputs != nil {
		flush := s.outputs.Flush
		if completing {
			flush = s.outputs.FlushCompletion
		}
		if err := flush(); err != nil {
			return refusal(fmt.Sprintf("save assigned task files: %v", err))
		}
		a := s.authority
		if err := a.CheckAssignment(a.AssignedRoot, a.Assigned, tasks.StateInProgress); err != nil {
			return refusal(fmt.Sprintf("assignment changed while saving task files: %v", err))
		}
	}
	return nil
}

// Retire waits for the last tool call and closes this iteration to new calls.
// The host can then audit under the lease without a worker changing the result.
func (s *Server) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}

// Authority returns the authority the server was built from.
func (s *Server) Authority() Authority { return s.authority }

// Serve runs one MCP session over rw until the peer closes it or ctx ends. Every request gets a
// reply; a notification never does. Malformed JSON answers -32700, an unknown method -32601, and an
// oversized frame is refused and skipped — the session continues.
func (s *Server) Serve(ctx context.Context, rw io.ReadWriter) error {
	reader := bufio.NewReaderSize(rw, 64<<10)
	var writeMu sync.Mutex
	write := func(frame any) error {
		data, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = rw.Write(append(data, '\n'))
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := readFrame(reader)
		if errors.Is(err, errFrameTooLarge) {
			if werr := write(errorResponse(nil, codeParse, "frame exceeds the 4 MiB limit")); werr != nil {
				return werr
			}
			continue
		}
		if len(line) > 0 {
			if reply := s.handle(ctx, line); reply != nil {
				if werr := write(reply); werr != nil {
					return werr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

var errFrameTooLarge = errors.New("frame too large")

// readFrame returns the next newline-terminated frame without its terminator. A frame over
// maxFrameBytes is drained to its newline and reported as errFrameTooLarge so the caller can
// refuse it and keep the session.
func readFrame(reader *bufio.Reader) ([]byte, error) {
	var frame []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(frame)+len(chunk) > maxFrameBytes {
			// Drain the rest of this line, then refuse it.
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = reader.ReadSlice('\n')
			}
			if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
				return nil, errors.Join(errFrameTooLarge, err)
			}
			return nil, errFrameTooLarge
		}
		frame = append(frame, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return bytes.TrimRight(frame, "\r\n"), err
		}
		return bytes.TrimRight(frame, "\r\n"), nil
	}
}

// JSON-RPC 2.0 error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func errorResponse(id json.RawMessage, code int, message string) *response {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}}
}

func resultResponse(id json.RawMessage, result any) *response {
	return &response{JSONRPC: "2.0", ID: id, Result: result}
}

// handle answers one frame; nil means "no reply" (a notification).
func (s *Server) handle(ctx context.Context, line []byte) *response {
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return errorResponse(nil, codeParse, "malformed JSON: "+err.Error())
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		if len(req.ID) == 0 {
			return nil
		}
		return errorResponse(req.ID, codeInvalidRequest, "not a JSON-RPC 2.0 request")
	}
	notification := len(req.ID) == 0 || bytes.Equal(req.ID, []byte("null"))
	if notification {
		// notifications/initialized, notifications/cancelled, and anything else fire-and-forget.
		return nil
	}
	if !validID(req.ID) {
		return errorResponse(nil, codeInvalidRequest, "request id must be a string or a number")
	}
	switch req.Method {
	case "initialize":
		return resultResponse(req.ID, s.initialize(req.Params))
	case "ping":
		return resultResponse(req.ID, map[string]any{})
	case "tools/list":
		return resultResponse(req.ID, map[string]any{"tools": s.toolDescriptors()})
	case "tools/call":
		result, err := s.call(ctx, req.Params)
		if err != nil {
			var rerr *rpcError
			if errors.As(err, &rerr) {
				return errorResponse(req.ID, rerr.Code, rerr.Message)
			}
			return errorResponse(req.ID, codeInternal, err.Error())
		}
		return resultResponse(req.ID, result)
	default:
		return errorResponse(req.ID, codeMethodNotFound, fmt.Sprintf("method %q is not served here — this socket answers the coop task tools only", req.Method))
	}
}

func (e *rpcError) Error() string { return e.Message }

func validID(id json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(id, &v); err != nil {
		return false
	}
	switch v.(type) {
	case string, float64:
		return true
	}
	return false
}

func (s *Server) initialize(params json.RawMessage) map[string]any {
	version := protocolVersion
	var offered struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(params, &offered) == nil && supportedProtocolVersions[offered.ProtocolVersion] {
		version = offered.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": ServerName, "version": serverVersion},
		"instructions":    s.instructions(),
	}
}

func (s *Server) instructions() string {
	if s.authority.Session != nil {
		return sessionInstructions + " " + tasks.TaskTextScope
	}
	return serverInstructions + " " + tasks.TaskTextScope
}

// serverInstructions and sessionInstructions are what a client shows its model about this server,
// in a loop box and in an interactive session.
const (
	serverInstructions  = "coop's task queue for this box. tasks_list lists the open tasks, and the finished ones only with state: done or a query; tasks_get reads any task; tasks_update_state, tasks_append_log, tasks_set_subtasks keep the assigned task's files current; tasks_update_state can mark a host handoff with needs_host when the task needs host-only access, and stop working the task until a host session resumes it; tasks_complete and tasks_block move it out of 10_in_progress, and tasks_wait returns it to 00_todo until another task is done; tasks_propose files newly discovered work, and tasks_set_waits_on makes a todo task wait for another one. Use tasks_block only for a human decision. tasks_update_state, tasks_append_log, tasks_set_subtasks, tasks_complete and tasks_block take only the task assigned to this run. A mutation on a task another live process holds or claims is refused."
	sessionInstructions = "coop's task queue for this session. The coop CLI is not installed in this box: change task state through these tools, never by moving task folders. tasks_list lists the open tasks, and the finished ones only with state: done or a query; tasks_get reads any task. tasks_claim a task before you work on it — it moves to 10_in_progress, owned by this session, so a coop loop leaves it alone. Keep its files current with tasks_update_state, tasks_append_log and tasks_set_subtasks; when a task needs host-only access, record needs_host with tasks_update_state, stop, and resume it in a host session. The host removes needs_host from task.md when it can run in a box again. Request completion with tasks_complete, use tasks_block only for a human decision, or hand it back with tasks_release. In a private checkout, completion_pending on tasks_list and tasks_get means this session saved a request. Only state done confirms closure. When the user answers a blocked task, call tasks_unblock with that answer to return it to Todo. tasks_propose files newly discovered work. Order the queue with tasks_set_waits_on, which makes a todo task wait until another task is done; it needs no one's permission. A change to a task someone else holds or claims is refused."
)

// toolResult is the MCP tools/call result shape: text content, flagged as an error when the tool
// refused or failed so the model reads the reason instead of a protocol fault.
type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func textResult(text string) *toolResult {
	return &toolResult{Content: []toolContent{{Type: "text", Text: text}}}
}

// jsonResult is one line, since every byte is an agent's context, and keeps <, > and & as they are:
// task text is full of them, and escaped an agent reads "\u003c" and may write it back.
func jsonResult(v any) *toolResult {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return refusal("encode result: " + err.Error())
	}
	return textResult(strings.TrimSuffix(text.String(), "\n"))
}

func refusal(text string) *toolResult {
	return &toolResult{Content: []toolContent{{Type: "text", Text: text}}, IsError: true}
}

func (s *Server) call(ctx context.Context, params json.RawMessage) (*toolResult, error) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil || call.Name == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "tools/call needs a tool name"}
	}
	t, ok := s.toolByName(call.Name)
	if !ok {
		return nil, &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("unknown tool %q — this socket serves only: %s", call.Name, s.toolNames())}
	}
	if len(call.Arguments) == 0 {
		call.Arguments = json.RawMessage("{}")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return refusal("this task session has ended"), nil
	}
	if r := missingRequiredArguments(t, call.Arguments); r != nil {
		s.rememberTerminalRefusal(call.Name, call.Arguments, r)
		return r, nil
	}
	if s.sessionGuard != nil {
		unlock, err := s.refreshPending()
		if err != nil {
			return refusal(fmt.Sprintf("refresh editor tasks: %v", err)), nil
		}
		defer unlock()
	}
	// The box can swap any folder in its workspace while this call runs. Pinned, every queue read
	// and write of the call stays in the folders the pin opened (tasks.PinQueues).
	release, err := tasks.PinQueues(s.authority.Workspace, s.authority.QueueRoots)
	if err != nil {
		r := refusal(fmt.Sprintf("open the task queues: %v", err))
		s.rememberTerminalRefusal(call.Name, call.Arguments, r)
		return r, nil
	}
	defer release()
	result := t.run(s, ctx, call.Arguments)
	if s.outputs != nil {
		item, ok, readErr := tasks.CurrentTask(s.authority.AssignedRoot, s.authority.Assigned)
		if s.refresh != nil && readErr == nil && ok && s.authority.CheckAssignment(s.authority.AssignedRoot, s.authority.Assigned, item.State) == nil {
			if err := s.refresh(item.State); err != nil {
				result.Content = append(result.Content, textResult("Task files could not be refreshed. Read the current task with tasks_get.").Content...)
			}
		}
	}
	if s.sessionFiles != nil {
		if err := s.sessionFiles.sync(s.authority); err != nil {
			result.Content = append(result.Content, textResult("Task files could not be refreshed. Read the current task with tasks_get before writing evidence.").Content...)
		}
	}
	s.rememberTerminalRefusal(call.Name, call.Arguments, result)
	return result, nil
}

func (s *Server) rememberTerminalRefusal(name string, args json.RawMessage, result *toolResult) {
	if result == nil || !result.IsError || (name != "tasks_complete" && name != "tasks_block") {
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(args, &in) != nil || in.ID == "" || in.ID != s.authority.Assigned || len(result.Content) == 0 {
		return
	}
	s.terminalRefusal = AssignedTerminalRefusal{Action: name, Detail: result.Content[0].Text}
}
