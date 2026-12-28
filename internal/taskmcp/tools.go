package taskmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// Text bounds a box can hand a tool, matching the fork-proposal limits the host already enforces.
const (
	lineLimit         = tasks.TaskLineLimit
	blockLimit        = tasks.TaskBlockLimit
	maxItems          = tasks.TaskListLimit
	searchQueryLimit  = 256
	searchResultLimit = 20
	searchByteLimit   = 64 << 10
	// logByteLimit is how much of a log.md tasks_get returns. Of 3,630 logs in co:op's own queue one
	// in 200 was longer than 27 KiB, and the longest was 146 KiB.
	logByteLimit = 32 << 10
)

type tool struct {
	name, description string
	schema            map[string]any
	run               func(s *Server, ctx context.Context, args json.RawMessage) *toolResult
	// session marks a tool only an interactive session (Authority.Session) is offered: a loop box
	// works the task its iteration assigned, so it never claims or releases one.
	session bool
	// loop marks a tool only a loop iteration is offered: it acts on the task the iteration holds.
	loop bool
}

// toolTable is THE tool set, in the order tools/list presents it. Adding a tool here is the whole
// change; doctor asserts a loop box sees exactly the non-session names and nothing shell-, exec-,
// or file-shaped.
var toolTable = []tool{
	{
		name:        "tasks_list",
		description: "List task summaries by state. Without state or query it lists the open tasks (todo, in_progress, blocked) and counts the finished ones in done; state: done lists the 20 finished last, newest first, with the total in matched. To find related work without reading the whole archive, use query for a literal ID/title search, which covers every state unless state narrows it. Searches and state: done return at most 20 complete summaries within 64 KiB, with total match and returned counts; narrow the query when truncated. unreadable_queues names a queue whose tasks are missing from the answer because it could not be read.",
		schema: withExample(object(map[string]any{
			"state": enumProp("Only tasks in this state. Omitted or empty: the open tasks when listing, every state when searching with query.", "", "todo", "in_progress", "blocked", "done"),
			"query": textProp("Optional case-insensitive literal substring of task ID or title, not a regex. Surrounding spaces are trimmed; omit rather than sending an empty query.", false, searchQueryLimit),
		}), map[string]any{"query": "retry", "state": "todo"}),
		run: (*Server).list,
	},
	{
		name:        "tasks_get",
		description: "Read one task: its task.md, state.md, log.md, and decision.md (when present; a long log.md comes as its newest 32 KiB, and log_omitted names the rest), plus its folder path for tmp/ and artifacts/. " + tasks.TaskFolderLinksRule,
		schema:      object(map[string]any{"id": idProp()}, "id"),
		run:         (*Server).get,
	},
	{
		name:        "tasks_claim",
		description: "Claim a task before you work on it: a todo task moves into 10_in_progress/ and this session becomes its owner, so a coop loop or another session leaves it alone until you complete, block or release it, or this session ends. Claiming a task already in progress makes it yours when nobody else holds it. Use the task tools for notes. Finish writing tmp/, screenshots/ and artifacts/ before handing off or moving the task. Refused when another live process holds or claims the task; a blocked task waits for a human's answer, a todo task waits for its not_before time when it has one, a needs_host task must be resumed in a host session, and a done task stays archived.",
		schema:      object(map[string]any{"id": idProp()}, "id"),
		run:         (*Server).claim,
		session:     true,
	},
	{
		name:        "tasks_update_state",
		description: "Patch state.md: send id and one or more fields to change. Omitted fields keep their saved values. Refresh before each commit and before pausing. Set needs_host to a short one-line reason when this task needs a host session: co:op records the reason and state, then marks the task for a host session. The host removes needs_host from task.md when it can run in a box again. A complete status cannot be combined with needs_host. A complete status is refused while Done so far or Traps still holds the template's <…> text.",
		schema: withExample(withMinProperties(object(map[string]any{
			"id":          idProp(),
			"status":      textProp("Where the task stands, e.g. in progress — tests next.", false, blockLimit),
			"done_so_far": textProp("What is finished and verified. Use the literal string \"—\" if nothing is finished.", true, blockLimit),
			"next_action": textProp("The next concrete step. If changing it to no next action, send the literal string \"none\"; never send null/empty.", false, blockLimit),
			"traps":       textProp("Gotchas for the next agent. If changing it when there are none, send the literal string \"—\"; never send null/empty.", true, blockLimit),
			"needs_host":  textProp("Optional one-line reason this task requires a host session. Omit to leave the marker unchanged; never send null or empty. Stop working the task after recording it.", false, lineLimit),
		}, "id"), 2), map[string]any{
			"id": "<exact task id>", "next_action": "Run the focused regression",
		}),
		run: (*Server).updateState,
	},
	{
		name:        "tasks_append_log",
		description: "Append an entry to the task's log.md journal: what you did and why (decisions, dead ends, surprises). Entries are appended, never rewritten.",
		schema: object(map[string]any{
			"id":    idProp(),
			"entry": textProp("The entry as markdown: a `## <date> — <what>` heading plus bullets.", true, blockLimit),
		}, "id", "entry"),
		run: (*Server).appendLog,
	},
	{
		name:        "tasks_complete",
		description: "Request completion after required verification passed. In a private session, a pending reply means the task stays open until the host applies the update. Report it as pending until tasks_get shows state done. List every required check that did not run after your final edits in unrun_checks, or send [] when all of them ran; a nonempty list refuses completion, so run those checks. If a required check needs host-only access, record needs_host with tasks_update_state and resume it in a host session; use tasks_block only for a human decision. Normal implementation needs its task-bound commit. If the task is already satisfied or an investigation reasonably could not reproduce the issue, send outcome plus concrete reason and evidence to close without a fake commit. A task the review reopened, whose existing commit already meets the finding, re-closes with a normal completion, without outcome. Save screenshots in screenshots/<view>/ only for visible UI changes or an explicit request. Before calling, promote any promised logs from tmp/ to artifacts/ and verify their durable paths, not links back into tmp/. Keep evidence in artifacts/, not compiled programs or rebuildable bulk: put those in tmp/ and record a binary's commit, sha256 and build command in log.md. Requires a nonempty, fully checked checklist. Refused while state.md's Done so far or Traps still holds the template's <…> text, or while log.md has no entry saying what changed and why: co:op's own notes do not count, and a no-change outcome's reason and evidence become its entry. Refused for a blocked task, which waits for a human's answer, and when another live process holds the task.",
		schema: object(map[string]any{
			"id":       idProp(),
			"outcome":  enumProp("Omit for normal implementation completion. No-change choices require reason and evidence.", "already_satisfied", "could_not_reproduce", "wont_fix"),
			"reason":   textProp("Why this truthful no-change outcome satisfies the task; required with outcome.", true, blockLimit),
			"evidence": textProp("Existing implementation and verification evidence, or exact reproduction attempts and retained logs; required with outcome.", true, blockLimit),
			"unrun_checks": map[string]any{
				"type":        "array",
				"description": "Every required check that did not run after your final edits, one per item. Send [] only when all of them ran. A nonempty list refuses completion: run those checks, or record needs_host with tasks_update_state if they require host-only access. Use tasks_block only for a human decision.",
				"maxItems":    maxItems,
				"items":       textProp("One required check that did not run, such as its exact command.", false, lineLimit),
			},
		}, "id", "unrun_checks"),
		run: (*Server).complete,
	},
	{
		name:        "tasks_block",
		description: "Park the task in 50_blocked/ on a one-way-door decision a human must make, writing its decision.md (question, why it is blocked, options, your recommendation). A person reads it without the code open, first as a notification: write simple English with short sentences and everyday words, and leave out function names, paths and commit ids unless the person must run or approve that exact thing. co:op letters the options in the order you give them (A, B, C), and the recommendation must start with the letter of the option you choose; one that names no option is refused and nothing moves. For several independent decisions, call it once per question: each call on the blocked task adds its question to decision.md, the same question again changes nothing, and the task returns to 00_todo/ only once a human answers every one. Write plain text: Markdown heading lines and HTML comments are refused. Refused when another live process holds the task.",
		schema: object(map[string]any{
			"id":             idProp(),
			"question":       textProp("The question for the human, in plain words, on one line they could answer aloud. It is shown alone in a notification.", false, lineLimit),
			"why":            textProp("What happened, and why the task cannot go on without an answer.", true, blockLimit),
			"options":        array(textProp("One option, written as <short name>: <what the person gets and what it costs>, then one small real example of that tradeoff, and what it does not cover when the person could think it does. Leave the letter out: co:op adds it.", false, lineLimit), "1 to 64 options, in the order co:op letters them: the first is A, the second B."),
			"recommendation": textProp("The letter of the option best for the product in the long term, then why: \"B. <why>\". The letter is the option's place in options, A first.", true, blockLimit),
		}, "id", "question", "why", "options", "recommendation"),
		run: (*Server).block,
	},
	{
		name:        "tasks_wait",
		description: "Return your assigned task to 00_todo/ until another task is done, when this one must not start or land before it. The loop skips it while that task is unfinished and works it again once it is in 99_done/; a person decides only when the task it waits for is blocked. Call it before committing anything for this task, which completes later with its one commit: save unfinished changes as a patch in its tmp/ folder, put the checkout back as you found it, and say in state.md how to resume. Refused for a task that is not in the queue, already done, or waiting for this one in turn. A human choice uses tasks_block instead.",
		schema: object(map[string]any{
			"id":     idProp(),
			"on":     textProp("The exact id of the task this one must wait for, as tasks_list reports it.", false, lineLimit),
			"reason": textProp("Why this task cannot go on before that one is done, for its log.md.", true, blockLimit),
		}, "id", "on", "reason"),
		run:  (*Server).wait,
		loop: true,
	},
	{
		name:        "tasks_set_waits_on",
		description: "Order the queue without asking the person: make a todo task wait until another task is done, or let it start without waiting. The loop and forks skip a waiting task and take it once the task it waits for is in 99_done/. It changes no work, and co:op notes the change and who made it in the task's log.md. Refused for a task that is not todo (removing a wait also takes a blocked task), for a wait on the task itself, on a task that is not in the queue, already done or in more than one queue, or on a task that waits for this one in turn, and for a task another live process holds or claims. The task you are working waits with tasks_wait instead.",
		schema: object(map[string]any{
			"id":       idProp(),
			"waits_on": prop("string", "The exact id of the task it must not start before, as tasks_list reports it, or an empty string to remove the wait."),
		}, "id", "waits_on"),
		run: (*Server).setWaitsOn,
	},
	{
		name:        "tasks_unblock",
		description: "Apply the user's answer to a question of an ordinary blocked task, and return the task to Todo once every question in its decision.md is answered. Give the answer the user supplied for this task, never an agent's proposed answer. The host keeps decisions involving fork assignments, review reopenings or work committed before blocking.",
		schema: object(map[string]any{
			"id":     idProp(),
			"answer": textProp("The user's resolution on one line.", false, lineLimit),
			"question": map[string]any{"type": "integer", "minimum": 1,
				"description": "The number of the question in decision.md that the answer is for, from 1. Without it the answer goes to the first open question, and an answer another question already holds is refused until you name the question."},
		}, "id", "answer"),
		run:     (*Server).unblock,
		session: true,
	},
	{
		name:        "tasks_release",
		description: "Hand back a task you claimed and will not finish in this session: it returns to 00_todo/ with its notes, so a coop loop or another session can take it. Refused when another live process holds or claims the task.",
		schema:      object(map[string]any{"id": idProp()}, "id"),
		run:         (*Server).release,
		session:     true,
	},
	{
		name:        "tasks_set_subtasks",
		description: "Rewrite the task's whole `## Subtasks` checklist — add, refine, reorder, or check items off. Send the complete list every time; it replaces the section. Check off only finished work: recording a required check as pending does not complete it. Do not drop required verification to allow completion.",
		schema: object(map[string]any{
			"id": idProp(),
			"subtasks": map[string]any{
				"type":        "array",
				"description": "The complete checklist, in order (1 to 64 items).",
				"minItems":    1,
				"maxItems":    maxItems,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"text": textProp("The subtask.", false, lineLimit),
						"done": prop("boolean", "Whether it is checked off; omitted means false."),
					},
					"required":             []string{"text"},
					"additionalProperties": false,
				},
			},
		}, "id", "subtasks"),
		run: (*Server).setSubtasks,
	},
	{
		name:        "tasks_propose",
		description: fmt.Sprintf("File separate work you spotted, without folding it into this task: ready work is kind task; only genuinely large work needing human scoping is kind backlog. When the call is close, file a task. A task with not_before waits in the queue, visible to a person, until that time. Fork proposals must also fit %d bytes of serialized JSON, including escaping and metadata.", tasks.TaskProposalFileLimit),
		schema: withExample(object(map[string]any{
			"kind":       enumProp("task (ready work) or backlog (genuinely large, needs human scoping).", "task", "backlog"),
			"title":      textProp("Title containing a letter or digit for its task id.", false, tasks.TaskTitleLimit),
			"context":    textProp("Problem, source location and impact; for observed failures, distinguish suspected cause from proven evidence and state remaining investigation. A passing retry does not prove the cause.", true, blockLimit),
			"acceptance": textProp("What proves it is done, preserving the failing behavior and denial assertions unless the human authorizes a contract change, including required green gates. Recording required verification as pending is not an alternative to passing it.", true, blockLimit),
			"approach":   textProp("The boring plan.", true, blockLimit),
			"subtasks":   array(textProp("One small, end-to-end, testable step.", false, lineLimit), "1 to 64 steps."),
			"queue":      prop("string", "Plain loops: optional queue root from tasks_list; defaults to the assigned task's queue. Forks always use the host-bound canonical queue; this field cannot redirect it."),
			"not_before": prop("string", "Optional, kind task only: an RFC 3339 time still ahead, with seconds and a zone (2026-12-01T14:08:00Z); no loop or claim starts the task before it."),
			"waits_on":   prop("string", "Optional, kind task only: the exact id of a task in the queue, as tasks_list reports it, that the new task must not start before. Not in a fork."),
		}, "kind", "title", "context", "acceptance", "approach", "subtasks"), map[string]any{
			"kind": "task", "title": "Investigate the crash-test timeout", "context": "test/application_test.exs timed out under full load; three isolated reruns passed; cause unknown.",
			"acceptance": "Preserve the abnormal-crash reason and supervisor-survival assertions. A missing or wrong crash reason still fails; required gates pass.",
			"approach":   "Capture evidence under load before choosing a fix; record any remaining uncertainty.", "subtasks": []string{"Investigate the timeout, preserve the contract and verify success and denial paths"},
		}),
		run: (*Server).propose,
	},
	{
		name:        "secrets_request",
		description: "Tell the person that your work needs a secret the project lists under box.secrets in .agent/project.yaml, such as an API key. A secret the project does not list yet is listed first: add its name there with one `- METHOD https://host/path` line per request that may carry it, as narrow as the work allows. It asks; it grants nothing. The person types the value into co:op themselves (`coop secrets add <NAME>`, or the Secrets page of the desktop app) and approves the request lines, and a new run can then use it. You never see, receive or choose the value, and no message can stand in for it: never ask the person to paste a secret into the conversation. Returns only how far the person's answer has come. Call it again later to check.",
		schema: object(map[string]any{
			"name":   textProp("The secret's name, exactly as box.secrets lists it.", false, lineLimit),
			"reason": textProp("One line the person reads: what the secret is needed for.", false, lineLimit),
		}, "name", "reason"),
		run: (*Server).requestSecret,
	},
}

func prop(kind, description string) map[string]any {
	return map[string]any{"type": kind, "description": description}
}

func idProp() map[string]any {
	p := prop("string", "The exact non-empty task id (its folder name), as tasks_list reports it.")
	p["minLength"] = 1
	return p
}

func textProp(description string, multiline bool, limit int) map[string]any {
	p := prop("string", description+" Must be "+tasks.TaskTextRequirement(multiline, limit)+".")
	p["minLength"] = 1
	return p
}

func enumProp(description string, values ...string) map[string]any {
	p := prop("string", description)
	p["enum"] = values
	return p
}

func array(items map[string]any, description string) map[string]any {
	return map[string]any{"type": "array", "description": description, "items": items, "minItems": 1, "maxItems": maxItems}
}

func object(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func withExample(schema, example map[string]any) map[string]any {
	schema["examples"] = []map[string]any{example}
	return schema
}

func withMinProperties(schema map[string]any, count int) map[string]any {
	schema["minProperties"] = count
	return schema
}

// ToolNames lists a loop box's tool set in presentation order — the fixed contract doctor asserts.
func ToolNames() []string { return names(offeredTools(false)) }

// offeredTools is the tool set a server offers, in presentation order: the loop's eleven, or for an
// interactive session the shared tools plus claim, unblock and release.
func offeredTools(session bool) []tool {
	out := make([]tool, 0, len(toolTable))
	for _, t := range toolTable {
		if t.session && !session || t.loop && session {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (s *Server) tools() []tool { return offeredTools(s.authority.Session != nil) }

func names(tools []tool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.name
	}
	return out
}

func (s *Server) toolNames() string { return strings.Join(names(s.tools()), ", ") }

func (s *Server) toolDescriptors() []map[string]any {
	tools := s.tools()
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{"name": t.name, "description": t.description, "inputSchema": t.schema})
	}
	return out
}

func (s *Server) toolByName(name string) (tool, bool) {
	for _, t := range s.tools() {
		if t.name == name {
			return t, true
		}
	}
	return tool{}, false
}

// Use the advertised order, not a second required-field registry. Present but invalid values
// still reach the strict decoder and field validators; this only makes omissions cheap to repair.
func missingRequiredArguments(t tool, raw json.RawMessage) *toolResult {
	if !utf8.Valid(raw) {
		return nil // Let the strict decoder reject malformed bytes without normalizing them.
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil
	}
	required, _ := t.schema["required"].([]string)
	var missing []string
	for _, name := range required {
		if _, present := fields[name]; !present {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	message := "missing required fields: " + strings.Join(missing, ", ") + "; resend the complete arguments object."
	properties, _ := t.schema["properties"].(map[string]any)
	for _, name := range missing {
		property, _ := properties[name].(map[string]any)
		if description, _ := property["description"].(string); description != "" {
			message += "\n" + name + ": " + description
		}
	}
	return refusal(message)
}

// decodeArgs decodes a tool's arguments strictly: an unknown field is a refusal, not a silent
// drop, so a misspelled argument never becomes a mutation with a missing value.
func decodeArgs(raw json.RawMessage, v any) *toolResult {
	// encoding/json replaces malformed UTF-8 before the string validator can see it.
	if !utf8.Valid(raw) {
		return refusal("invalid arguments: send valid UTF-8 JSON")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return refusal("invalid arguments: expected an object of named arguments")
	}
	target := reflect.ValueOf(v).Elem()
	typ := target.Type()
	for name, value := range fields {
		index := -1
		var expected []string
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			key := field.Tag.Get("json")
			expected = append(expected, key)
			if key == name {
				index = i
			}
		}
		if index < 0 {
			return refusal(fmt.Sprintf("invalid argument %q: expected fields %s", name, strings.Join(expected, ", ")))
		}
		field := target.Field(index)
		shape := argumentShape(field.Type())
		if field.Kind() == reflect.Slice || field.Type() == reflect.TypeFor[requiredStrings]() {
			var err error
			value, err = arrayArgument(value)
			if err != nil {
				return refusal(fmt.Sprintf("invalid argument %s: expected %s: %v", name, shape, err))
			}
		}
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.DisallowUnknownFields()
		if err := dec.Decode(field.Addr().Interface()); err != nil {
			return refusal(fmt.Sprintf("invalid argument %s: expected %s: %v", name, shape, err))
		}
	}
	return nil
}

// arrayArgument accepts the array itself or one JSON encoding of it. Decode elements
// separately to keep null from silently becoming a string or a zero-valued item.
func arrayArgument(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return nil, err
		}
		raw = json.RawMessage(encoded)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	if items == nil {
		return nil, errors.New("null is not an array")
	}
	for _, item := range items {
		if bytes.Equal(bytes.TrimSpace(item), []byte("null")) {
			return nil, errors.New("array items must not be null")
		}
	}
	return raw, nil
}

func argumentShape(typ reflect.Type) string {
	if typ == reflect.TypeFor[optionalString]() {
		return "a string"
	}
	if typ == reflect.TypeFor[questionNumber]() {
		return "a whole number from 1"
	}
	if typ == reflect.TypeFor[requiredStrings]() {
		typ = reflect.TypeFor[[]string]()
	}
	switch typ.Kind() {
	case reflect.Slice:
		if typ.Elem().Kind() == reflect.String {
			return "an array of strings (or a string containing that JSON array)"
		}
		return "an array of objects; each item takes text (string) and optional done (boolean)"
	case reflect.Bool:
		return "a boolean"
	default:
		return "a string"
	}
}

// Omitted optional values keep their defaults; explicit null is not a boolean or string.
// encoding/json otherwise silently converts it to the zero value, allowing invalid mutations.
type nonNullString string

func (s *nonNullString) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return &json.UnmarshalTypeError{Value: "null", Type: reflect.TypeFor[string]()}
	}
	return json.Unmarshal(raw, (*string)(s))
}

type optionalString struct {
	present bool
	value   string
}

func (s *optionalString) UnmarshalJSON(raw []byte) error {
	var value nonNullString
	if err := value.UnmarshalJSON(raw); err != nil {
		return err
	}
	s.present = true
	s.value = string(value)
	return nil
}

// requiredStrings is a list that must be sent even when empty: encoding/json reads an omitted
// field and an explicit null alike as an empty list, and for unrun_checks an empty list claims that
// every required check ran.
type requiredStrings struct {
	present bool
	values  []string
}

func (s *requiredStrings) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return &json.UnmarshalTypeError{Value: "null", Type: reflect.TypeFor[[]string]()}
	}
	s.present = true
	return json.Unmarshal(raw, &s.values)
}

type nonNullBool bool

func (b *nonNullBool) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return &json.UnmarshalTypeError{Value: "null", Type: reflect.TypeFor[bool]()}
	}
	return json.Unmarshal(raw, (*bool)(b))
}

// questionNumber is an optional question number in decision.md, from 1. An omitted one stays 0, the
// first open question; an explicit 0, a negative number, a fraction or null is refused rather than
// read as that default.
type questionNumber int

func (n *questionNumber) UnmarshalJSON(raw []byte) error {
	var v int
	if err := json.Unmarshal(raw, &v); err != nil || v < 1 {
		return &json.UnmarshalTypeError{Value: string(raw), Type: reflect.TypeFor[int]()}
	}
	*n = questionNumber(v)
	return nil
}

// located is a task and the queue root it was found under.
type located struct {
	root string
	item tasks.Item
}

// locate finds a task by exact id across the queue roots. A slug fragment is not enough here: a
// machine caller must never mutate a task it only partially named. Every tool that names a task
// starts here, so each refuses a queue the box has pointed elsewhere by swapping a folder for a
// link: the queue is checked from the workspace before it is read (tasks.FindTaskByID). Only the
// named task's folders are opened, and the names in its state folder listed, so a call reads no
// other task. An id in another letter case than the task's folder is refused: a case-insensitive
// disk would open the folder, while the task's lease and claim records are keyed by the folder's
// name.
func (s *Server) locate(id string) (located, *toolResult) {
	if id == "" {
		return located{}, refusal("id is required")
	}
	var hits []located
	for _, root := range s.authority.QueueRoots {
		item, ok, err := tasks.FindTaskByID(s.authority.Workspace, root, id)
		if err != nil {
			return located{}, refusal(fmt.Sprintf("read queue %s: %v", root, err))
		}
		if ok {
			hits = append(hits, located{root: root, item: item})
		}
	}
	switch len(hits) {
	case 1:
		// The loop leases (queue, ID). Check again on every lookup, including
		// the one after validating a completion against the commit history.
		if id == s.authority.Assigned && hits[0].root != s.authority.AssignedRoot {
			return located{}, refusal(fmt.Sprintf("the assigned task %s is no longer in its leased queue", id))
		}
		if id == s.authority.Assigned && s.authority.CheckAssignment != nil {
			if err := s.authority.CheckAssignment(hits[0].root, id, hits[0].item.State); err != nil {
				return located{}, refusal(err.Error())
			}
		}
		return hits[0], nil
	case 0:
		return located{}, refusal(fmt.Sprintf("no task with id %q in the queue — tasks_list shows the open tasks, and its query finds finished ones too", id))
	default:
		return located{}, refusal(fmt.Sprintf("task id %q exists in %d queues — the queues must be repaired before it can be touched", id, len(hits)))
	}
}

// underLease runs mutate on a task that is not the assigned one: it leases the task for the call
// and releases it after. A task another live process holds is refused before anything is touched;
// the assigned task runs under the launching iteration's own lease and never leases twice. A done
// task is final: a lease taken on it would clear the receipt that marks its completion accepted.
func (s *Server) underLease(loc located, verb string, mutate func() error) *toolResult {
	if loc.item.ID == s.authority.Assigned {
		if err := mutate(); err != nil {
			return refusal(fmt.Sprintf("%s %s: %v", verb, loc.item.ID, err))
		}
		return nil
	}
	if loc.item.State == tasks.StateDone {
		return refusal(fmt.Sprintf("%s is done and its folder is final — %s refused", loc.item.ID, verb))
	}
	if r := s.boxWriteRefusal(loc, verb); r != nil {
		return r
	}
	lease, observed, err := tasks.TryTaskLease(loc.root, loc.item, s.authority.Owner)
	if err != nil {
		return refusal(fmt.Sprintf("%s %s: %v", verb, loc.item.ID, err))
	}
	if lease == nil {
		return heldRefusal(loc.item.ID, verb, observed.String())
	}
	// A box session claims under the lease authority this lease now holds, so a claim that landed
	// after the first check is visible here, and no new one can land until the write is done.
	if r := s.boxWriteRefusal(loc, verb); r != nil {
		if releaseErr := lease.Release(); releaseErr != nil {
			return refusal(fmt.Sprintf("%s %s: %v", verb, loc.item.ID, releaseErr))
		}
		return r
	}
	err = mutate()
	if releaseErr := lease.Release(); releaseErr != nil {
		err = errors.Join(err, releaseErr)
	}
	if err != nil {
		return refusal(fmt.Sprintf("%s %s: %v", verb, loc.item.ID, err))
	}
	return nil
}

// assignedOnlyRefusal keeps a loop iteration's box to the task the loop assigned it: there the
// tools that write a task's files or move it (update_state, append_log, set_subtasks, complete,
// block) refuse every other task, held or not. Without it a worker could close or park a task it
// was never given, with the host's own receipt and no commit. An interactive session has no
// assignment and claims what it works, and a server with neither is unchanged.
func (s *Server) assignedOnlyRefusal(loc located, verb string) *toolResult {
	if s.authority.Assigned == "" || loc.item.ID == s.authority.Assigned {
		return nil
	}
	return refusal(fmt.Sprintf("%s %s refused: this run is assigned %s and changes only that task", verb, loc.item.ID, s.authority.Assigned))
}

// boxActor is whose claims count as this box's own: the interactive session's, or nobody's in a
// loop box, which works its assignment under the iteration's lease and owns no claim.
func (s *Server) boxActor() tasks.ClaimActor {
	if s.authority.Session != nil {
		return *s.authority.Session
	}
	return tasks.ClaimActor{}
}

// boxWriteRefusal keeps the box off a task someone else holds — a live claim, a person's claim or a
// fork's assignment (tasks.BoxWriteRefusal) — with a reason it can relay to the person.
func (s *Server) boxWriteRefusal(loc located, verb string) *toolResult {
	if s.pending[filepath.Join(loc.root, loc.item.ID)] {
		return refusal("this task is waiting for the session update to reach the project")
	}
	err := tasks.BoxWriteRefusal(loc.root, loc.item.ID, s.boxActor())
	switch {
	case err == nil:
		return nil
	case errors.Is(err, tasks.ErrTaskTakenOver):
		return refusal(fmt.Sprintf("%s %s refused: %v", verb, loc.item.ID, err)) // it already names the new holder
	}
	return refusal(fmt.Sprintf("%s %s refused: %v — leave it to its owner, who can release it", verb, loc.item.ID, err))
}

func heldRefusal(id, verb, holder string) *toolResult {
	return refusal(fmt.Sprintf("task %s is held by another live process (%s) — %s refused; leave that task alone and keep to your own", id, holder, verb))
}

type listedTask struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	State    string `json:"state"`
	Queue    string `json:"queue"`
	Subtasks struct {
		Done  int `json:"done"`
		Total int `json:"total"`
	} `json:"subtasks"`
	Assigned    bool   `json:"assigned,omitempty"`
	HasDecision bool   `json:"has_decision,omitempty"`
	WaitsOn     string `json:"waits_on,omitempty"`
	NeedsHost   string `json:"needs_host,omitempty"`
	// NotBefore is the time a todo task must not start before, which is why tasks_claim refuses it.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Claim, in an interactive session, says who holds a live task: "yours" for the session's own
	// claim, else its owner, so the agent finds its work again after a provider switch.
	Claim             string `json:"claim,omitempty"`
	CompletionPending bool   `json:"completion_pending,omitempty"`
}

func (s *Server) listed(root string, item tasks.Item) listedTask {
	out := listedTask{ID: item.ID, Title: item.Title, State: tasks.StateLabel(item.State), Queue: root,
		Assigned: item.ID == s.authority.Assigned && root == s.authority.AssignedRoot, HasDecision: item.HasDecision, WaitsOn: item.WaitsOn,
		NeedsHost: item.NeedsHost, NotBefore: item.NotBefore}
	out.Subtasks.Total = len(item.Subtasks)
	for _, done := range item.Subtasks {
		if done {
			out.Subtasks.Done++
		}
	}
	if s.authority.Session != nil && (item.State == tasks.StateTodo || item.State == tasks.StateInProgress) {
		claim, err := tasks.SessionClaimLabel(root, item.ID, *s.authority.Session)
		if err != nil {
			claim = "unknown: its claim record cannot be read"
		}
		out.Claim = claim
		out.CompletionPending = s.pending[filepath.Join(root, item.ID)]
	}
	return out
}

func (s *Server) list(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		State nonNullString  `json:"state"`
		Query optionalString `json:"query"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	query := ""
	if in.Query.present {
		if r := checkText("query", in.Query.value, false, searchQueryLimit); r != nil {
			return r
		}
		query = strings.ToLower(strings.TrimSpace(in.Query.value))
	}
	if in.State != "" {
		known := false
		for _, st := range tasks.TaskStates {
			known = known || tasks.StateLabel(st) == string(in.State)
		}
		if !known {
			return refusal(fmt.Sprintf("unknown state %q — one of todo, in_progress, blocked, done", in.State))
		}
	}
	// Finished tasks are listed only when asked for, by state or by a search of every state, and only
	// then read: the archive only grows.
	openOnly := in.State == "" && query == ""
	archive := string(in.State) == tasks.StateLabel(tasks.StateDone) && query == ""
	read := tasks.ReadTaskTreeBelow
	if openOnly || in.State != "" && string(in.State) != tasks.StateLabel(tasks.StateDone) {
		read = tasks.ReadOpenTaskTreeBelow
	}
	done := 0
	out := []listedTask{}
	matched := 0
	finished := map[string]time.Time{} // when each task of an archive listing finished, by its folder
	extra := map[string]any{}          // what the answer says beside its tasks
	var unreadable []string
	for _, root := range s.authority.QueueRoots {
		items, err := read(s.authority.Workspace, root)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("read queue %s: %v", root, err))
			continue
		}
		for _, item := range items {
			if in.State != "" && tasks.StateLabel(item.State) != string(in.State) {
				continue
			}
			if openOnly && item.State == tasks.StateDone {
				done++
				continue
			}
			if query != "" && !strings.Contains(strings.ToLower(item.ID), query) && !strings.Contains(strings.ToLower(item.Title), query) {
				continue
			}
			matched++
			summary := s.listed(root, item)
			if query != "" {
				// Even a match beyond the returned prefix needs a useful refusal
				// if no narrower query could ever return its whole summary.
				if r := boundedTasks([]listedTask{summary}, 1, searchHint, nil); r.IsError {
					return r
				}
			}
			if archive {
				finished[filepath.Join(root, item.ID)] = tasks.FolderChanged(item.Dir)
			}
			if query == "" || len(out) < searchResultLimit {
				out = append(out, summary)
			}
		}
	}
	if len(unreadable) == len(s.authority.QueueRoots) && len(unreadable) > 0 {
		return refusal(strings.Join(unreadable, "\n"))
	}
	if len(unreadable) > 0 {
		// One damaged queue of a monorepo hides only its own tasks, and the answer says so.
		extra["unreadable_queues"] = unreadable
	}
	if query != "" {
		return boundedTasks(out, matched, searchHint, extra)
	}
	if archive {
		at := func(t listedTask) time.Time { return finished[filepath.Join(t.Queue, t.ID)] }
		slices.SortStableFunc(out, func(a, b listedTask) int { return at(b).Compare(at(a)) })
		out = out[:min(len(out), searchResultLimit)]
		// Nobody asked for one task here, so a summary too big for any answer is left out and counted.
		out = slices.DeleteFunc(out, func(t listedTask) bool {
			return boundedTasks([]listedTask{t}, 1, archiveHint, nil).IsError
		})
		return boundedTasks(out, matched, archiveHint, extra)
	}
	if openOnly {
		extra["done"] = done
		if done > 0 {
			extra["hint"] = "Finished tasks are only counted here. List the newest with state: done, or find one with query."
		}
	}
	extra["tasks"] = out
	return jsonResult(extra)
}

// What a bounded listing says about the tasks it leaves out.
const (
	searchHint  = "Narrow query or select a state to see omitted matches."
	archiveHint = "These tasks finished last. Find an older one with query, a part of its ID (which starts with its date) or title."
)

// Fit a complete deterministic prefix; count omissions even after the result cap.
// Measure the actual MCP result because escaping titles and text can expand it.
func boundedTasks(out []listedTask, matched int, hint string, extra map[string]any) *toolResult {
	for {
		result := map[string]any{"tasks": out, "matched": matched, "returned": len(out), "truncated": len(out) < matched}
		maps.Copy(result, extra)
		if len(out) < matched {
			result["hint"] = hint
		}
		reply := jsonResult(result)
		data, err := json.Marshal(reply)
		if err != nil {
			return refusal("encode search result: " + err.Error())
		}
		if len(data) <= searchByteLimit || len(out) == 0 {
			return reply
		}
		if len(out) == 1 {
			return refusal(fmt.Sprintf("task %q summary exceeds the 64 KiB search limit; use tasks_get with that id, or narrow query to other tasks", out[0].ID))
		}
		out = out[:len(out)-1]
	}
}

// newestLog returns the end of a log.md, at most limit bytes from the start of a line (or from inside
// the last one when it alone is longer), and how many bytes before it were cut. Text a review supplied is data only between its two markers, so a part
// that would begin inside such a block begins after it.
func newestLog(log string, limit int) (string, int) {
	if len(log) <= limit {
		return log, 0
	}
	rest := log[len(log)-limit:]
	// The byte before says whether the part already begins at a line.
	if log[len(log)-limit-1] != '\n' {
		_, lines, _ := strings.Cut(rest, "\n")
		if strings.TrimSpace(lines) == "" {
			// One line longer than the limit ends the log: its end says more than nothing.
			for len(rest) > 0 && !utf8.RuneStart(rest[0]) {
				rest = rest[1:]
			}
		} else {
			rest = lines
		}
	}
	if end := strings.Index(rest, "END UNTRUSTED REVIEW EVIDENCE"); end >= 0 && !strings.Contains(rest[:end], "BEGIN UNTRUSTED REVIEW EVIDENCE") {
		_, rest, _ = strings.Cut(rest[end:], "\n")
	}
	return rest, len(log) - len(rest)
}

func (s *Server) get(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID string `json:"id"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	files, err := tasks.ReadTaskFiles(s.authority.Workspace, loc.item.Dir)
	if err != nil {
		return refusal(fmt.Sprintf("read task %s: %v", loc.item.ID, err))
	}
	summary := s.listed(loc.root, loc.item)
	result := map[string]any{
		"id": summary.ID, "title": summary.Title, "state": summary.State, "queue": summary.Queue,
		"dir": loc.item.Dir, "subtasks": summary.Subtasks, "assigned": summary.Assigned,
		"files_source": "editable task files in the checkout", "files": files,
	}
	if log, cut := newestLog(files["log.md"], logByteLimit); cut > 0 {
		files["log.md"] = log
		result["log_omitted"] = fmt.Sprintf("log.md is its newest part. Its first %d bytes are left out; read them in %s when you need them.",
			cut, filepath.Join(loc.item.Dir, "log.md"))
	}
	if summary.NeedsHost != "" {
		result["needs_host"] = summary.NeedsHost
	}
	if summary.CompletionPending {
		result["completion_pending"] = true
	}
	if summary.Claim != "" {
		result["claim"] = summary.Claim
	}
	return jsonResult(result)
}

func (s *Server) updateState(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID         string         `json:"id"`
		Status     optionalString `json:"status"`
		DoneSoFar  optionalString `json:"done_so_far"`
		NextAction optionalString `json:"next_action"`
		Traps      optionalString `json:"traps"`
		NeedsHost  optionalString `json:"needs_host"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if !in.Status.present && !in.DoneSoFar.present && !in.NextAction.present && !in.Traps.present && !in.NeedsHost.present {
		return refusal("no state fields supplied: send at least one of status, done_so_far, next_action, traps, or needs_host")
	}
	for _, f := range []struct {
		name      string
		value     optionalString
		multiline bool
	}{{"status", in.Status, false}, {"done_so_far", in.DoneSoFar, true}, {"next_action", in.NextAction, false}, {"traps", in.Traps, true}, {"needs_host", in.NeedsHost, false}} {
		if !f.value.present {
			continue
		}
		if r := checkText(f.name, f.value.value, f.multiline, blockLimit); r != nil {
			return r
		}
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if r := s.assignedOnlyRefusal(loc, "update state of"); r != nil {
		return r
	}
	// A host user can resume as soon as needs_host becomes visible.
	if in.NeedsHost.present {
		if r := s.saveClaimFiles(loc, false); r != nil {
			return r
		}
	}
	if r := s.underLease(loc, "update state of", func() error {
		fields, err := tasks.ReadTaskState(loc.item.Dir)
		if err != nil {
			return err
		}
		if in.Status.present {
			fields.Status = in.Status.value
		}
		if in.DoneSoFar.present {
			fields.DoneSoFar = in.DoneSoFar.value
		}
		if in.NextAction.present {
			fields.NextAction = in.NextAction.value
		}
		if in.Traps.present {
			fields.Traps = in.Traps.value
		}
		if gaps := stateTemplateGaps(fields); len(gaps) > 0 && statusSaysComplete(fields.Status) {
			return errors.New("a complete status keeps no template text: " + strings.Join(gaps, "; "))
		}
		if in.NeedsHost.present {
			if statusSaysComplete(fields.Status) {
				return errors.New("needs_host cannot be set with a complete status")
			}
			if loc.item.State != tasks.StateTodo && loc.item.State != tasks.StateInProgress {
				return fmt.Errorf("needs_host can only be set on a todo or in-progress task, not %s", tasks.StateLabel(loc.item.State))
			}
			return tasks.MarkTaskNeedsHost(loc.item, fields, strings.TrimSpace(in.NeedsHost.value))
		}
		return tasks.WriteTaskState(loc.item.Dir, loc.item.Title, fields)
	}); r != nil {
		return r
	}
	if in.NeedsHost.present {
		s.endClaimFiles(loc, false)
		return textResult(fmt.Sprintf("%s needs a host session: %s — stop working this task now. A person continues it in a host session, then runs coop tasks resume on the host when it can run in a box again", loc.item.ID, strings.TrimSpace(in.NeedsHost.value)))
	}
	return textResult(fmt.Sprintf("state.md of %s updated", loc.item.ID))
}

func (s *Server) appendLog(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID    string `json:"id"`
		Entry string `json:"entry"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if r := checkText("entry", in.Entry, true, blockLimit); r != nil {
		return r
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if r := s.assignedOnlyRefusal(loc, "append to log of"); r != nil {
		return r
	}
	if r := s.underLease(loc, "append to log of", func() error {
		return tasks.AppendTaskLogEntry(loc.item.Dir, in.Entry)
	}); r != nil {
		return r
	}
	return textResult(fmt.Sprintf("entry appended to log.md of %s", loc.item.ID))
}

const completionEvidenceHandoff = " — write nothing more inside that folder. Host finalization removes tmp/; never cite tmp/ as retained evidence. Cite only durable artifacts you verified before completion, or say the full log was not retained. Stored output is not independent proof a check ran."

// bulkNote reports completion warnings without asking the agent to edit a
// closed task. Start the walk at the workspace so swapped links stay out.
func (s *Server) bulkNote(dir string) string {
	headline, facts, bulk := tasks.TaskBulkWarningBelow(s.authority.Workspace, dir)
	if headline == "" {
		return ""
	}
	if bulk {
		facts = append(facts, "Leave the folder as it is and say what these files are in your final reply, so a person can decide what to keep.")
	}
	return "\n\n" + headline + ".\n" + strings.Join(facts, "\n")
}

func (s *Server) complete(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID          string          `json:"id"`
		Outcome     optionalString  `json:"outcome"`
		Reason      optionalString  `json:"reason"`
		Evidence    optionalString  `json:"evidence"`
		UnrunChecks requiredStrings `json:"unrun_checks"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if r := checkUnrunChecks(in.UnrunChecks); r != nil {
		return r
	}
	claim := CompletionClaim{Outcome: "implemented"}
	if in.Outcome.present {
		claim.Outcome, claim.Reason, claim.Evidence = in.Outcome.value, in.Reason.value, in.Evidence.value
		switch claim.Outcome {
		case "already_satisfied", "could_not_reproduce", "wont_fix":
		default:
			return refusal("invalid outcome: use already_satisfied, could_not_reproduce, or wont_fix")
		}
		if !in.Reason.present || !in.Evidence.present {
			return refusal("no-change completion requires both reason and evidence")
		}
		if r := checkText("reason", claim.Reason, true, blockLimit); r != nil {
			return r
		}
		if r := checkText("evidence", claim.Evidence, true, blockLimit); r != nil {
			return r
		}
	} else if in.Reason.present || in.Evidence.present {
		return refusal("reason and evidence require a no-change outcome")
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if r := s.assignedOnlyRefusal(loc, "complete"); r != nil {
		return r
	}
	if loc.item.State == tasks.StateDone {
		// A receipt means it was accepted, even with open items: a person can force-close a task. A
		// done folder without one is an unowned move, which still has to show a finished checklist.
		if !tasks.HasCompletionReceipt(loc.root, loc.item) {
			if err := tasks.RequireCompletedChecklist(loc.item); err != nil {
				return refusal(err.Error())
			}
		}
		return textResult(fmt.Sprintf("%s is already done", loc.item.ID) + completionEvidenceHandoff + s.bulkNote(loc.item.Dir))
	}
	// Completion waits for the human's answer even on the iteration's own task.
	if loc.item.State == tasks.StateBlocked {
		if s.authority.Session != nil {
			return refusal(fmt.Sprintf("%s is blocked. Use tasks_unblock with the user's answer before claiming it again", loc.item.ID))
		}
		return refusal(fmt.Sprintf("%s is blocked on a decision for a human, who returns it to todo with `coop tasks unblock %s` — leave it alone", loc.item.ID, loc.item.ID))
	}
	if loc.item.ID != s.authority.Assigned {
		if claim.NoChange() && s.authority.Session != nil {
			// Host completion checks no commit, so a session closes a no-change task plainly.
			return refusal("outcome closes a loop's assigned task; in this session, record the reason and evidence with tasks_append_log, then call tasks_complete without outcome")
		}
		if claim.NoChange() {
			return refusal("no-change completion is available only for the assigned task")
		}
		if r := unrunChecksRefusal(loc.item.ID, in.UnrunChecks.values); r != nil {
			return r
		}
		if r := s.boxWriteRefusal(loc, "complete"); r != nil {
			return r
		}
		if r := completionRecordRefusal(loc.item, false); r != nil {
			return r
		}
		// Another task: the host's own trusted completion — its lease, receipt, and normalization —
		// so the loop's completion audit sees a controller-owned move, not an unowned one. It judges
		// the claim again under that lease, where no new claim can land.
		if r := s.saveClaimFiles(loc, true); r != nil {
			return r
		}
		if s.sessionClose != nil {
			var close tasks.SessionCompletion
			var err error
			if s.folderSession {
				close, err = tasks.PrepareFolderCompletion(loc.root, loc.item, s.boxActor())
			} else {
				head, readErr := forkspace.GitOutErr(s.privateRepo, "rev-parse", "--verify", "HEAD^{commit}")
				if readErr != nil {
					return refusal(fmt.Sprintf("read session commit: %v", readErr))
				}
				close, err = tasks.PrepareSessionCompletion(loc.root, loc.item, s.boxActor(), head)
			}
			if err == nil {
				err = s.sessionClose(close)
			}
			if err != nil {
				return refusal(fmt.Sprintf("save completion for %s: %v", loc.item.ID, err))
			}
			s.pending[filepath.Join(loc.root, loc.item.ID)] = true
			s.endClaimFiles(loc, false)
			when := "when the session exits"
			if s.sessionGuard != nil {
				when = "after the editor turn ends"
			}
			return textResult(fmt.Sprintf("Completion pending for %s. The host checks %s. The task stays open until the host applies the update, including any required approval. Report it as pending without polling or retrying. Only state done confirms closure.", loc.item.ID, when))
		}
		earlier, err := tasks.CompleteBoxTask(s.authority.Workspace, loc.root, loc.item, s.boxActor())
		if err != nil {
			if errors.Is(err, tasks.ErrTaskLeased) {
				return heldRefusal(loc.item.ID, "complete", "leased")
			}
			return refusal(fmt.Sprintf("complete %s: %v", loc.item.ID, err))
		}
		s.endClaimFiles(loc, true)
		// A final review still waiting on an earlier task is what `coop tasks done` tells a person
		// too, so the agent can tell its user.
		if earlier != "" {
			earlier = "\n\n" + earlier
		}
		dir := filepath.Join(loc.root, tasks.StateDone, loc.item.ID)
		return textResult(fmt.Sprintf("%s moved to %s/", loc.item.ID, tasks.StateDone) + completionEvidenceHandoff + earlier + s.bulkNote(dir))
	}
	// The assigned task moves under the launching iteration's lease; the host finalizes it after
	// the box exits (commit binding, receipt, tmp/ removal). Normalizing here keeps state.md's
	// lifecycle fields truthful the moment the folder lands in done.
	if err := tasks.RequireCompletedChecklist(loc.item); err != nil {
		return refusal(err.Error())
	}
	if r := unrunChecksRefusal(loc.item.ID, in.UnrunChecks.values); r != nil {
		return r
	}
	if r := completionRecordRefusal(loc.item, claim.NoChange()); r != nil {
		return r
	}
	if check := s.authority.ValidateAssignedCompletion; check != nil {
		if err := check(claim); err != nil {
			return refusal(fmt.Sprintf("complete %s: %v; the task has not moved — repair the problem and retry tasks_complete in this turn", loc.item.ID, err))
		}
	}
	if r := s.saveOutputs(true); r != nil {
		return r
	}
	// Binding validation and output publication may take time. Re-read the checklist immediately
	// before moving; the host finalizer checks it again after provider exit.
	loc, r = s.locate(in.ID)
	if r != nil {
		return r
	}
	if err := tasks.RequireCompletedChecklist(loc.item); err != nil {
		return refusal(err.Error())
	}
	dir := filepath.Join(loc.root, tasks.StateDone, loc.item.ID)
	if claim.NoChange() {
		if err := tasks.CompleteTaskWithClosure(loc.root, loc.item, tasks.TaskClosure(claim)); err != nil {
			return refusal(fmt.Sprintf("complete %s: %v", loc.item.ID, err))
		}
		s.movedOutputs(tasks.StateDone)
	} else {
		if err := tasks.MoveTaskDir(loc.root, loc.item, tasks.StateDone); err != nil {
			return refusal(fmt.Sprintf("complete %s: %v", loc.item.ID, err))
		}
		s.movedOutputs(tasks.StateDone)
		if err := tasks.NormalizeTaskState(loc.item.ID, dir, "complete", "none", "—", "—"); err != nil {
			return refusal(fmt.Sprintf("%s moved to %s/ but its state.md could not be normalized: %v", loc.item.ID, tasks.StateDone, err))
		}
	}
	result := fmt.Sprintf("%s moved to %s/", loc.item.ID, tasks.StateDone)
	if claim.NoChange() {
		result = fmt.Sprintf("%s closed as %s", loc.item.ID, strings.ReplaceAll(claim.Outcome, "_", " "))
	}
	return textResult(result + completionEvidenceHandoff + s.bulkNote(dir))
}

func (s *Server) block(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID             string   `json:"id"`
		Question       string   `json:"question"`
		Why            string   `json:"why"`
		Options        []string `json:"options"`
		Recommendation string   `json:"recommendation"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if r := checkText("question", in.Question, false, lineLimit); r != nil {
		return r
	}
	if r := checkText("why", in.Why, true, blockLimit); r != nil {
		return r
	}
	if r := checkText("recommendation", in.Recommendation, true, blockLimit); r != nil {
		return r
	}
	if len(in.Options) == 0 || len(in.Options) > maxItems {
		return refusal(fmt.Sprintf("options needs 1 to %d entries", maxItems))
	}
	for _, option := range in.Options {
		if r := checkText("options", option, false, lineLimit); r != nil {
			return r
		}
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if r := s.assignedOnlyRefusal(loc, "block"); r != nil {
		return r
	}
	if loc.item.State == tasks.StateDone {
		return refusal(fmt.Sprintf("%s is already done — a shipped task is not blocked from the box; a human reopens it with `coop tasks block`", loc.item.ID))
	}
	decision := tasks.Decision{Question: in.Question, Why: in.Why, Options: in.Options, Recommendation: in.Recommendation}
	// Before anything moves: text that would forge the human's answer, or a recommendation that
	// names none of the options, is refused, not parked.
	if err := tasks.CheckDecisionRequest(decision); err != nil {
		return refusal(err.Error())
	}
	if loc.item.ID != s.authority.Assigned {
		if r := s.boxWriteRefusal(loc, "block"); r != nil {
			return r
		}
		if r := s.saveClaimFiles(loc, false); r != nil {
			return r
		}
		if err := tasks.BlockBoxTask(loc.root, loc.item, s.boxActor()); err != nil {
			if errors.Is(err, tasks.ErrTaskLeased) {
				return heldRefusal(loc.item.ID, "block", "leased")
			}
			return refusal(fmt.Sprintf("block %s: %v", loc.item.ID, err))
		}
		s.endClaimFiles(loc, false)
	} else if loc.item.State != tasks.StateBlocked {
		// HEAD is read before the move, so a commit landing meanwhile counts as made after the block.
		head := ""
		if s.authority.BlockHead != nil {
			if read, err := s.authority.BlockHead(); err == nil {
				head = read
			}
		}
		if r := s.saveOutputs(false); r != nil {
			return r
		}
		if err := tasks.MoveTaskDir(loc.root, loc.item, tasks.StateBlocked); err != nil {
			return refusal(fmt.Sprintf("block %s: %v", loc.item.ID, err))
		}
		s.movedOutputs(tasks.StateBlocked)
		s.blockHead = head
	}
	dir := filepath.Join(loc.root, tasks.StateBlocked, loc.item.ID)
	added, err := tasks.AddDecision(dir, loc.item.ID, loc.item.Title, decision)
	if err != nil {
		return refusal(fmt.Sprintf("%s is in %s/ but this question could not be written to its decision.md: %v", loc.item.ID, tasks.StateBlocked, err))
	}
	result := fmt.Sprintf("%s moved to %s/ with its decision.md — a human resolves it; stop working it", loc.item.ID, tasks.StateBlocked)
	if added.Total > 1 {
		result = fmt.Sprintf("%s is in %s/; this is question %d of %d in its decision.md, and it returns to %s/ once a human answers them all — stop working it",
			loc.item.ID, tasks.StateBlocked, added.Number, added.Total, tasks.StateTodo)
	}
	if added.EarlierAnswers != "" {
		// The human had answered its last questions; those answers are not lost, but they are the
		// reason to be sure this is a NEW question before the human is asked again.
		result += fmt.Sprintf(". It had been answered (%q); that decision is kept in its log.md", added.EarlierAnswers)
	}
	return textResult(result)
}

// wait hands the task this iteration holds back to the queue until another task is done
// (tasks.WaitForTask). A fork's projection holds one task and cannot see the queue the other is in,
// so a fork task finishes or blocks instead.
func (s *Server) requestSecret(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if r := checkText("name", in.Name, false, lineLimit); r != nil {
		return r
	}
	if r := checkText("reason", in.Reason, false, lineLimit); r != nil {
		return r
	}
	if s.authority.RequestSecret == nil {
		return refusal("this run cannot ask for a secret; tell the person which secret the work needs and stop there")
	}
	if s.authority.CheckAssignment != nil {
		if _, r := s.locate(s.authority.Assigned); r != nil {
			return r
		}
	}
	state, err := s.authority.RequestSecret(in.Name, in.Reason)
	if err != nil {
		return refusal(err.Error())
	}
	return textResult(in.Name + ": " + state)
}

func (s *Server) wait(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID     string `json:"id"`
		On     string `json:"on"`
		Reason string `json:"reason"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if r := checkText("on", in.On, false, lineLimit); r != nil {
		return r
	}
	if r := checkText("reason", in.Reason, true, blockLimit); r != nil {
		return r
	}
	if s.authority.ProposalOutbox != "" {
		return refusal("a fork works one task and cannot wait for another: finish it, or park it with tasks_block if it must not land yet")
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if loc.item.ID != s.authority.Assigned {
		return refusal(fmt.Sprintf("only the task assigned to this run can wait, and %s is not it", loc.item.ID))
	}
	// The base is read first and the binding check runs from it, so a commit landing meanwhile is one
	// the loop's post-exit audit sees as made after the wait.
	base := ""
	if s.authority.WaitBase != nil {
		head, err := s.authority.WaitBase()
		if err != nil {
			return refusal(fmt.Sprintf("wait %s: co:op could not read the history to check for its commit: %v", loc.item.ID, err))
		}
		base = head
	}
	if shas, err := tasks.TaskCommits(s.authority.Workspace, base, loc.item.ID); err != nil {
		return refusal(fmt.Sprintf("wait %s: co:op could not read the history to check for its commit: %v", loc.item.ID, err))
	} else if len(shas) > 0 {
		return refusal(fmt.Sprintf("%s already has a commit with its Coop-Task trailer (%s), and a task completes with one commit, so it cannot wait now: finish it, or park it with tasks_block if it must not land yet", loc.item.ID, strings.Join(shas, ", ")))
	}
	if r := s.saveOutputs(false); r != nil {
		return r
	}
	if err := tasks.WaitForTask(s.authority.QueueRoots, tasks.QueuedTask{Root: loc.root, Item: loc.item}, in.On, in.Reason); err != nil {
		return refusal(fmt.Sprintf("wait %s: %v", loc.item.ID, err))
	}
	s.movedOutputs(tasks.StateTodo)
	if s.waitBase == "" {
		s.waitBase = base
	}
	return textResult(fmt.Sprintf("%s moved to %s/ and waits for %s — stop working it; the loop works it again once %s is done", loc.item.ID, tasks.StateTodo, in.On, in.On))
}

// setWaitsOn is tasks_set_waits_on: it orders the queue (tasks.SetWaitsOn) under the lease every
// write takes, so a task another live process holds or claims is refused. It reaches only the
// queues of this box's project (Authority.QueueRoots), so another project's task reads as missing.
func (s *Server) setWaitsOn(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID      string        `json:"id"`
		WaitsOn nonNullString `json:"waits_on"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	on := string(in.WaitsOn)
	if s.authority.ProposalOutbox != "" {
		return refusal("a fork works one task and cannot see the queue: leave the order of the queue to the project's own session")
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	// The task this run works waits only through tasks_wait, which checks for its commit; after
	// that it sits in todo, where this tool would let it change or drop its own wait unchecked.
	if loc.item.ID == s.authority.Assigned {
		return refusal(fmt.Sprintf("%s is the task this run works: make it wait with tasks_wait, and leave its wait to the loop once it waits", loc.item.ID))
	}
	changed := false
	if r := s.underLease(loc, "set the wait of", func() error {
		// Read again under the lease: the task may have moved or changed its wait since locate.
		current, ok, err := tasks.FindTaskByID(s.authority.Workspace, loc.root, loc.item.ID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("it is no longer in the queue")
		}
		changed, err = tasks.SetWaitsOn(s.authority.QueueRoots, current, on, s.actorName())
		return err
	}); r != nil {
		return r
	}
	switch {
	case !changed && on == "":
		return textResult(fmt.Sprintf("%s waits for no task", loc.item.ID))
	case !changed:
		return textResult(fmt.Sprintf("%s already waits for %s", loc.item.ID, on))
	case on == "":
		return textResult(fmt.Sprintf("%s no longer waits for another task — the loop can take it now", loc.item.ID))
	}
	return textResult(fmt.Sprintf("%s waits for %s — the loop takes it once %s is done", loc.item.ID, on, on))
}

// actorName is who a log.md note names for this box's agent: the interactive session's actor, or
// the loop agent and the task it works.
func (s *Server) actorName() string {
	if s.authority.Session != nil {
		return tasks.JournalActor(*s.authority.Session)
	}
	if s.authority.Assigned != "" {
		return "the loop agent working " + s.authority.Assigned
	}
	return "an agent in a box"
}

// claim and release are an interactive session's own lifecycle: it has no task assigned, so it
// claims the one it works and hands back one it will not finish. Both run on the host's task
// authority (tasks.ClaimSessionTask, tasks.ReleaseSessionTask), bound to the session's process.
func (s *Server) claim(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID string `json:"id"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if s.pending[filepath.Join(loc.root, loc.item.ID)] {
		return refusal("this task is waiting for the session update to reach the project")
	}
	replaced, err := tasks.ClaimSessionTask(loc.root, loc.item, *s.authority.Session)
	if err != nil {
		if errors.Is(err, tasks.ErrTaskLeased) {
			return heldRefusal(loc.item.ID, "claim", "leased")
		}
		return refusal(fmt.Sprintf("claim %s: %v", loc.item.ID, err))
	}
	result := fmt.Sprintf("%s is claimed by this session, in %s/ — keep its files current as you work, then finish with tasks_complete, tasks_block or tasks_release", loc.item.ID, tasks.StateInProgress)
	if replaced != "" {
		result += fmt.Sprintf(". Its previous owner had stopped (%s)", replaced)
	}
	if note := tasks.ReopenedClaimNote(loc.root, loc.item.ID); note != "" {
		result += ". " + note
	}
	return textResult(result)
}

func (s *Server) unblock(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID       string         `json:"id"`
		Answer   string         `json:"answer"`
		Question questionNumber `json:"question"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	questions, err := tasks.UnblockSessionTask(loc.root, loc.item, *s.authority.Session, int(in.Question), in.Answer)
	if err != nil {
		if errors.Is(err, tasks.ErrTaskLeased) {
			return heldRefusal(loc.item.ID, "unblock", "leased")
		}
		return refusal(fmt.Sprintf("unblock %s: %v", loc.item.ID, err))
	}
	if questions != nil {
		answered := 0
		var open []string
		for i, q := range questions {
			if q.Answered {
				answered++
			} else {
				open = append(open, fmt.Sprintf("%d. %s", i+1, q.Question))
			}
		}
		return textResult(fmt.Sprintf("%s stays in %s/ with the user's answer in decision.md: %d of %d questions are answered. Still open: %s. Ask the user for those answers and pass each with its question number",
			loc.item.ID, tasks.StateBlocked, answered, len(questions), strings.Join(open, "; ")))
	}
	return textResult(fmt.Sprintf("%s is in %s/ with the user's answer in decision.md", loc.item.ID, tasks.StateTodo))
}

func (s *Server) release(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID string `json:"id"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if s.pending[filepath.Join(loc.root, loc.item.ID)] {
		return refusal("this task is waiting for the session update to reach the project")
	}
	switch loc.item.State {
	case tasks.StateTodo:
		// Only an unclaimed todo task is already handed back; a claim on one is still a claim to give up.
		if _, owned, err := tasks.ReadTaskClaim(loc.root, loc.item.ID); err != nil {
			return refusal(fmt.Sprintf("release %s: %v", loc.item.ID, err))
		} else if !owned {
			return textResult(fmt.Sprintf("%s is already in %s/ with no claim", loc.item.ID, tasks.StateTodo))
		}
	case tasks.StateInProgress:
	case tasks.StateBlocked:
		return refusal(fmt.Sprintf("%s is blocked on a decision only a human can answer; use tasks_unblock when they answer", loc.item.ID))
	default:
		return refusal(fmt.Sprintf("%s is done; completed work stays in the archive", loc.item.ID))
	}
	if r := s.saveClaimFiles(loc, false); r != nil {
		return r
	}
	if err := tasks.ReleaseSessionTask(loc.root, loc.item, *s.authority.Session); err != nil {
		if errors.Is(err, tasks.ErrTaskLeased) {
			return heldRefusal(loc.item.ID, "release", "leased")
		}
		return refusal(fmt.Sprintf("release %s: %v", loc.item.ID, err))
	}
	s.endClaimFiles(loc, false)
	return textResult(fmt.Sprintf("%s returned to %s/ with its notes; this session no longer owns it", loc.item.ID, tasks.StateTodo))
}

func (s *Server) setSubtasks(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		ID       string `json:"id"`
		Subtasks []struct {
			Text string      `json:"text"`
			Done nonNullBool `json:"done"`
		} `json:"subtasks"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	if len(in.Subtasks) == 0 || len(in.Subtasks) > maxItems {
		return refusal(fmt.Sprintf("subtasks needs 1 to %d entries — send the complete list", maxItems))
	}
	items := make([]tasks.Subtask, 0, len(in.Subtasks))
	for _, st := range in.Subtasks {
		if r := checkText("subtasks[].text", st.Text, false, lineLimit); r != nil {
			return r
		}
		items = append(items, tasks.Subtask{Text: st.Text, Done: bool(st.Done)})
	}
	loc, r := s.locate(in.ID)
	if r != nil {
		return r
	}
	if r := s.assignedOnlyRefusal(loc, "rewrite subtasks of"); r != nil {
		return r
	}
	if r := s.underLease(loc, "rewrite subtasks of", func() error {
		return tasks.RewriteSubtasks(loc.item.Dir, items)
	}); r != nil {
		return r
	}
	done := 0
	for _, st := range items {
		if st.Done {
			done++
		}
	}
	return textResult(fmt.Sprintf("subtasks of %s rewritten: %d/%d done", loc.item.ID, done, len(items)))
}

func (s *Server) propose(_ context.Context, args json.RawMessage) *toolResult {
	var in struct {
		Kind       string        `json:"kind"`
		Title      string        `json:"title"`
		Context    string        `json:"context"`
		Acceptance string        `json:"acceptance"`
		Approach   string        `json:"approach"`
		Subtasks   []string      `json:"subtasks"`
		Queue      nonNullString `json:"queue"`
		NotBefore  nonNullString `json:"not_before"`
		WaitsOn    nonNullString `json:"waits_on"`
	}
	if r := decodeArgs(args, &in); r != nil {
		return r
	}
	kind := tasks.ForkProposalKind(in.Kind)
	if kind != tasks.ForkProposalTask && kind != tasks.ForkProposalBacklog {
		return refusal(`kind must be "task" or "backlog"`)
	}
	draft := tasks.TaskDraft{Kind: kind, Title: in.Title, Context: in.Context, Acceptance: in.Acceptance, Approach: in.Approach, Subtasks: in.Subtasks, NotBefore: string(in.NotBefore), WaitsOn: string(in.WaitsOn)}
	if s.authority.ProposalOutbox != "" {
		if draft.WaitsOn != "" {
			return refusal("propose: a fork cannot see the queue, so its proposal cannot wait for a task: leave out waits_on")
		}
		// A fork's projection has no canonical queue: the host imports the outbox when it lands.
		path, err := tasks.WriteForkProposal(s.authority.Workspace, s.authority.ProposalOutbox, draft)
		if err != nil {
			return refusal("propose: " + err.Error())
		}
		name := filepath.Base(path)
		message := fmt.Sprintf("proposal filed as %s — the host imports it into the canonical queue when this fork lands", name)
		if s.showProposal != nil && s.showProposal(name) != nil {
			// A display failure must not invite a duplicate submission.
			message += ". The proposal was saved but this box could not refresh its copy."
		}
		return textResult(message)
	}
	root, r := s.proposalRoot(string(in.Queue))
	if r != nil {
		return r
	}
	if draft.WaitsOn != "" && kind == tasks.ForkProposalTask {
		if err := tasks.CheckNewWaitsOn(s.authority.QueueRoots, draft.WaitsOn); err != nil {
			return refusal("propose: " + err.Error())
		}
	}
	item, err := tasks.CreateDraftTask(s.authority.Workspace, root, draft)
	if err != nil {
		return refusal("propose: " + err.Error())
	}
	where := tasks.StateTodo
	if kind == tasks.ForkProposalBacklog {
		where = tasks.StateBacklog
	}
	if draft.WaitsOn != "" {
		return textResult(fmt.Sprintf("filed %s under %s/ of %s, waiting for %s — a loop works it once that task is done; stay on your own task", item.ID, where, root, draft.WaitsOn))
	}
	if draft.NotBefore != "" {
		return textResult(fmt.Sprintf("filed %s under %s/ of %s, waiting until %s — a loop works it after that; stay on your own task", item.ID, where, root, draft.NotBefore))
	}
	return textResult(fmt.Sprintf("filed %s under %s/ of %s — a later iteration works it; stay on your own task", item.ID, where, root))
}

// proposalRoot picks the queue a proposal lands in: the one named, else the assigned task's, else
// the first configured root.
func (s *Server) proposalRoot(queue string) (string, *toolResult) {
	roots := s.authority.QueueRoots
	if queue != "" {
		if !slices.Contains(roots, queue) {
			return "", refusal(fmt.Sprintf("unknown queue %q — one of: %s", queue, strings.Join(roots, ", ")))
		}
		return queue, nil
	}
	if s.authority.AssignedRoot != "" {
		return s.authority.AssignedRoot, nil
	}
	return roots[0], nil
}

// checkUnrunChecks refuses an unrun_checks list that was never sent, or whose entries a task file
// could not carry. The tool dispatcher reports an omitted field first; this keeps the handler from
// ever reading an omission as "every check ran".
func checkUnrunChecks(list requiredStrings) *toolResult {
	if !list.present {
		return refusal("unrun_checks is required: list every required check that did not run after your final edits, or send [] when all of them ran")
	}
	if len(list.values) > maxItems {
		return refusal(fmt.Sprintf("unrun_checks takes at most %d entries", maxItems))
	}
	for _, check := range list.values {
		if r := checkText("unrun_checks", check, false, lineLimit); r != nil {
			return r
		}
	}
	return nil
}

// unrunChecksRefusal turns away a completion whose worker reports a required check it did not run.
// Workers ticked such a check with the excuse appended to its checklist text, and only the final
// review caught it, after the loop had moved on.
func unrunChecksRefusal(id string, unrun []string) *toolResult {
	if len(unrun) == 0 {
		return nil
	}
	return refusal(fmt.Sprintf("%s has not moved: required checks did not run after the final edits: %s. Run them and call tasks_complete again with unrun_checks []; if they require host-only access, record needs_host with tasks_update_state and resume in a host session. Use tasks_block only for a human decision", id, strings.Join(unrun, "; ")))
}

// completionRecordRefusal keeps Coop's scaffold out of a completed task: one night's final review
// reopened 7 of 12 tasks only because log.md held nothing but the template header, and completed
// state.md files still read the template's <…> Traps text. A no-change outcome writes its reason and
// evidence to log.md itself, so it needs no entry first. Completion repairs a malformed state.md, so
// only a readable one is checked.
func completionRecordRefusal(item tasks.Item, noChange bool) *toolResult {
	var gaps []string
	if fields, err := tasks.ReadTaskState(item.Dir); err == nil {
		gaps = stateTemplateGaps(fields)
	}
	if !noChange {
		hasEntry, err := tasks.TaskLogHasEntry(item.Dir)
		if err != nil {
			return refusal(fmt.Sprintf("complete %s: read log.md: %v", item.ID, err))
		}
		if !hasEntry {
			gaps = append(gaps, "log.md has no entry yet: append what changed and why with tasks_append_log (co:op's own notes do not count)")
		}
	}
	if len(gaps) == 0 {
		return nil
	}
	return refusal(fmt.Sprintf("%s has not moved: %s. Then call tasks_complete again", item.ID, strings.Join(gaps, "; ")))
}

// stateTemplateGaps names each state.md field a completed task keeps that still holds template
// text, with what tasks_update_state should send instead.
func stateTemplateGaps(fields tasks.TaskStateFields) []string {
	repairs := map[string]string{
		"Done so far": "send done_so_far: what is finished and verified",
		"Traps":       "send traps: the gotchas for the next agent, or \"—\" when there are none",
	}
	var gaps []string
	for _, label := range tasks.StateTemplateFields(fields) {
		gaps = append(gaps, fmt.Sprintf("%s (%s)", tasks.StateTemplateText([]string{label}), repairs[label]))
	}
	return gaps
}

// statusSaysComplete reads a status the way completion writes one: "complete", or "complete — …".
func statusSaysComplete(status string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(status)), "complete")
}

// checkText refuses text a task file must never carry: empty, over its limit, invalid UTF-8, or
// control characters (newlines and tabs allowed only where a block is expected).
func checkText(field, value string, multiline bool, limit int) *toolResult {
	if tasks.ValidTaskText(value, multiline, limit) {
		return nil
	}
	return refusal(field + " must be " + tasks.TaskTextRequirement(multiline, limit))
}
