package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/worker"
)

// Spec is one tool as every surface registers it.
type Spec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only"` // changes no chat
}

// program stands in a description for how a shell runs crosschat; Listed fills it in.
const program = "{crosschat}"

// specs are the tools a model gets, in a main chat of any engine; a sub-agent gets none. Every other verb is the
// command line's, named in the last line of chats. The words are for a model that knows nothing else about crosschat.
var specs = []Spec{
	{"chats", "The user's other coding chats on this computer: Claude Code, Codex, OpenCode and omp, each a session of its own. Lists the running ones with address, engine, state, folder and last activity; yours is marked. With `chat`, shows that one: its last request, its last answer, and the file with its whole conversation.\n\n" +
		"Everything else is in the shell, `" + program + " --help`: show, branch, reload, rename or move a chat, search or save its conversation, watch it, see its screen, press its keys, interrupt it, schedule a message, take back an end.",
		json.RawMessage(`{"type":"object","properties":{"chat":{"type":"string","description":"An address from the list."},"ended":{"type":"boolean","description":"List ended chats too, the newest 100."}},"additionalProperties":false}`), true},
	{"message", "Write to another of the user's chats. It starts a turn there, or waits for the running one to end, and names you as the sender. Do it when the user asks, or to answer a chat that wrote to you. That chat knows nothing of this conversation: say all it needs.",
		json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","description":"An address from chats."},"text":{"type":"string","description":"The message."},"answer":{"type":"boolean","description":"Bring the answer back. It arrives here on its own when that turn ends, so go on with your work or end your turn."}},"required":["to","text"],"additionalProperties":false}`), false},
	{"new_chat", "Start a new chat for the user in a terminal window of its own. It goes on without you. Do it when the user asks for a chat; for help with your own work use a sub-agent.",
		json.RawMessage(`{"type":"object","properties":{"engine":{"type":"string","enum":["claude","codex","opencode","omp"],"description":"Default yours."},"name":{"type":"string","description":"What the chat list calls it."},"directory":{"type":"string","description":"The folder it works in; default yours."},"model":{"type":"string","description":"Default the engine's own."},"effort":{"type":"string","description":"Default the engine's own."},"prompt":{"type":"string","description":"Its first message. It knows nothing of this conversation: say all it needs."}},"additionalProperties":false}`), false},
	{"end_chat", "End a chat when its running turn is over. Do it only when the user asks. Its conversation is kept.",
		json.RawMessage(`{"type":"object","properties":{"chat":{"type":"string","description":"An address from chats; leave it out to end this chat."}},"additionalProperties":false}`), false},
}

// Listed is the tools a model gets, as a surface registers them.
func Listed() []Spec {
	out := slices.Clone(specs)
	run := engine.ShellProgram()
	for i := range out {
		out[i].Description = strings.ReplaceAll(out[i].Description, program, run)
	}
	return out
}

// callerSelf is the calling chat of a tool that works without one too.
func callerSelf(ctx context.Context, reg *registry.Registry) *registry.Chat {
	c, err := address.Resolve(ctx, reg, "self")
	if err != nil {
		return nil
	}
	return &c
}

func chats(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat  string `json:"chat"`
		Ended bool   `json:"ended"`
	}
	if err := decode("chats", args, &a); err != nil {
		return Result{}, err
	}
	if a.Chat != "" {
		return oneChat(ctx, reg, a.Chat)
	}
	list, err := json.Marshal(map[string]bool{"all": a.Ended})
	if err != nil {
		return Result{}, err
	}
	res, err := ls(ctx, reg, nil, list)
	if err != nil {
		return Result{}, err
	}
	self := callerSelf(ctx, reg)
	if self == nil {
		return Result{Text: res.Text}, nil
	}
	mine, err := address.Of(ctx, reg, *self)
	if err != nil {
		return Result{}, err
	}
	lines := strings.Split(res.Text, "\n")
	for i, line := range lines {
		if i > 0 && strings.HasPrefix(line, mine+"  ") {
			lines[i] = strings.TrimRight(line, " ") + "  (this chat)"
		}
	}
	return Result{Text: strings.Join(lines, "\n")}, nil
}

// oneChat is what chats shows of one chat: the last exchange whole.
func oneChat(ctx context.Context, reg *registry.Registry, target string) (Result, error) {
	c, err := address.Resolve(ctx, reg, target)
	if err != nil {
		return Result{}, err
	}
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	state := c.State
	if c.WaitingFor != "" {
		state += ", for " + c.WaitingFor
	}
	lines := []string{
		addr + " · " + c.Engine + " · " + state + " · " + dash(c.Directory),
		"model: " + dash(strings.TrimSpace(c.Model+" "+c.Effort)),
		"conversation: " + dash(c.TranscriptPath),
	}
	if c.LastErrorAt > c.LastAnswerAt {
		lines = append(lines, "its last turn failed: "+c.LastError)
	}
	lines = append(lines, "", "last request, "+when(c.LastPromptAt)+":", dash(c.LastPrompt), "", "last answer, "+when(c.LastAnswerAt)+":", dash(c.LastAnswer))
	return Result{Text: strings.Join(lines, "\n")}, nil
}

func message(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		To     string `json:"to"`
		Text   string `json:"text"`
		Answer bool   `json:"answer"`
	}
	if err := decode("message", args, &a); err != nil {
		return Result{}, err
	}
	if a.To == "" || a.Text == "" {
		return Result{}, errors.New("message: to and text are required")
	}
	if err := FireDue(ctx, reg); err != nil {
		return Result{}, err
	}
	to, err := address.Resolve(ctx, reg, a.To)
	if err != nil {
		return Result{}, err
	}
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return Result{}, err
	}
	// The answer of a chat that is not running may be days away: nothing waits for it, and the chat is told how to reply.
	back := a.Answer && to.Running()
	d, err := callOne(ctx, reg, caller, label, a.To, callArgs{Message: a.Text, answerLater: back})
	if err != nil {
		return Result{}, err
	}
	text := fmt.Sprintf("%s to %q", d.Delivery, d.To)
	if d.Reason != "" {
		text += ": " + d.Reason
	}
	switch {
	case back:
		if err := worker.Start(ctx, "answer", "--message", strconv.FormatInt(d.MessageID, 10)); err != nil {
			return Result{}, fmt.Errorf("message: sent, but its answer will not come back by itself: %w", err)
		}
		text += ". Its answer will arrive here."
	case a.Answer:
		text += ". No answer comes back by itself."
	}
	return Result{Text: text}, nil
}

// WorkAnswer is the detached worker of message with answer: it waits for the end of the turn that took message id, for
// as long as that takes, and sends what the turn answered, or why it did not, back to the sender as a message.
func WorkAnswer(ctx context.Context, reg *registry.Registry, id int64) error {
	m, err := reg.Message(ctx, id)
	if err != nil {
		return err
	}
	to, err := reg.Get(ctx, m.ToChat)
	if err != nil {
		return err
	}
	sender, err := reg.Get(ctx, m.FromChat)
	if err != nil {
		return err
	}
	var d turnData
	log := startLog(ctx, to)
	log.follow(to, envelope.Arrival(m.Body), true)
	if m, err = pollDeliveryUntil(ctx, reg, to.ChatID, id, time.Time{}); err != nil {
		return err
	}
	if m.DeliveredAt == 0 {
		err = fmt.Errorf("the message was not delivered: %s", cmp.Or(m.FailedReason, "the chat ended first"))
	} else {
		err = awaitTurn(ctx, reg, to.ChatID, m.DeliveredAt, id, answerSettle, time.Time{}, log, &d)
	}
	var body string
	switch {
	case errors.Is(err, ErrAskSuperseded):
		body = envelope.Answer(m.Body, "(Another message reached that chat in the same turn: this may answer that one.)\n\n"+d.Answer)
	case err != nil:
		body = envelope.NoAnswer(m.Body, cmp.Or(d.Error, err.Error()))
	case d.Answer == "":
		body = envelope.NoAnswer(m.Body, "its turn ended without one")
	default:
		body = envelope.Answer(m.Body, d.Answer)
	}
	if to, err = reg.Get(ctx, to.ChatID); err != nil {
		return err
	}
	label, err := fromLabel(ctx, reg, &to)
	if err != nil {
		return err
	}
	if _, err := reg.Post(ctx, registry.Mail{To: sender, From: &to, FromLabel: label, Body: body}); err != nil {
		return err
	}
	return worker.StartTurns(ctx, reg, sender.ChatID)
}

// answerSettle is how long the answering chat stays idle before its answer counts: a follow-on turn is still the answer.
const answerSettle = 2 * time.Second

func newForUser(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Engine    string `json:"engine,omitempty"`
		Name      string `json:"name,omitempty"`
		Directory string `json:"directory,omitempty"`
		Model     string `json:"model,omitempty"`
		Effort    string `json:"effort,omitempty"`
		Prompt    string `json:"prompt,omitempty"`
	}
	if err := decode("new_chat", args, &a); err != nil {
		return Result{}, err
	}
	if self := callerSelf(ctx, reg); self != nil {
		a.Engine, a.Directory = cmp.Or(a.Engine, self.Engine), cmp.Or(a.Directory, self.Directory)
		caller = self
	}
	start, err := json.Marshal(a)
	if err != nil {
		return Result{}, err
	}
	res, err := newChat(ctx, reg, caller, start)
	return Result{Text: res.Text}, err
}

func endChat(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat string `json:"chat"`
	}
	if err := decode("end_chat", args, &a); err != nil {
		return Result{}, err
	}
	c, err := chatOrCaller(ctx, reg, "end_chat", a.Chat, caller)
	if err != nil {
		return Result{}, err
	}
	res, err := requestKill(ctx, reg, c, false)
	return Result{Text: res.Text}, err
}
