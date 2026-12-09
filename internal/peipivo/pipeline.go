package peipivo

import (
	"context"
	"strings"
	"supportbot/internal/bot"
	"supportbot/internal/diagnostics"
	"supportbot/internal/domain"
	"supportbot/internal/telegram"
	"sync"
	"time"
)

type TicketAPI interface {
	GetTicket(context.Context, int64) *Ticket
	List(context.Context, int) []int64
	Reply(context.Context, int64, string) *PostedReply
	ReplyTo(context.Context, int64, int64, string) *PostedReply
	Priority(context.Context, int64, string) bool
	Resolve(context.Context, int64) Lookup
	AttachmentMedia(ticket, message int64, attachment Attachment) telegram.Media
}

// RelayAPI uploads operator files and posts operator replies.
type RelayAPI interface {
	Upload(ctx context.Context, name string, data []byte) (string, error)
	ReplyWith(ctx context.Context, ticket int64, text string, attachments []string) *PostedReply
}

type ticketBackoff struct {
	Failures int
	At       time.Time
}
type Answerer struct {
	Client        TicketAPI
	LLM           domain.LLM
	Store         domain.Store
	Rate          *bot.RateLimiter
	Notifier      *bot.Notifier
	Forwarder     *bot.Forwarder
	Gaps          domain.Gaps
	State         *bot.ConversationState
	Channels      bot.ChannelStore
	Now           func() time.Time
	locks         bot.KeyedLock
	slots         chan struct{}
	mu            sync.Mutex
	active, rerun map[int64]bool
	backoff       map[int64]ticketBackoff
	wg            sync.WaitGroup
	ctx           context.Context
	cancel        context.CancelFunc
	closed        bool
}

func NewAnswerer(ctx context.Context, c TicketAPI, llm domain.LLM, store domain.Store, rate *bot.RateLimiter, notifier *bot.Notifier, forward *bot.Forwarder, gaps domain.Gaps, state *bot.ConversationState, max int) *Answerer {
	if max < 1 {
		max = 1
	}
	work, cancel := context.WithCancel(ctx)
	return &Answerer{Client: c, LLM: llm, Store: store, Rate: rate, Notifier: notifier, Forwarder: forward, Gaps: gaps, State: state, Now: time.Now, slots: make(chan struct{}, max), active: map[int64]bool{}, rerun: map[int64]bool{}, backoff: map[int64]ticketBackoff{}, ctx: work, cancel: cancel}
}
func (a *Answerer) Schedule(id int64) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	if a.active[id] {
		a.rerun[id] = true
		a.mu.Unlock()
		return
	}
	a.active[id] = true
	a.wg.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.wg.Done()
		for {
			a.mu.Lock()
			delete(a.rerun, id)
			a.mu.Unlock()
			a.Handle(a.ctx, id)
			a.mu.Lock()
			if !a.rerun[id] || a.ctx.Err() != nil {
				delete(a.active, id)
				delete(a.rerun, id)
				a.mu.Unlock()
				return
			}
			a.mu.Unlock()
		}
	}()
}
func (a *Answerer) markRerun(id int64) { a.mu.Lock(); a.rerun[id] = true; a.mu.Unlock() }
func (a *Answerer) Drain(ctx context.Context) {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		a.cancel()
	}
}
func (a *Answerer) Handle(ctx context.Context, id int64) {
	if diagnostics.CorrelationID(ctx) == "" {
		ctx = diagnostics.WithCorrelation(ctx, diagnostics.NewID())
	}
	ctx = diagnostics.WithOperation(ctx, "peipivo", "ticket_turn")
	diagnostics.Payload(ctx, "Peipivo ticket turn metadata", map[string]any{"ticket_id": id})
	select {
	case a.slots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-a.slots }()
	unlock, e := a.locks.Lock(ctx, id)
	if e != nil {
		return
	}
	defer unlock()
	if e = a.answer(ctx, id); e != nil && ctx.Err() == nil {
		diagnostics.Error(ctx, "Peipivo ticket processing failed", e)
		if a.Notifier != nil {
			a.Notifier.Notify(ctx, bot.Message("ticket.error.context", id), 0, e)
		}
	}
}
func (a *Answerer) backingOff(id int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.backoff[id]
	return ok && a.Now().Before(entry.At)
}
func (a *Answerer) clear(id int64) {
	a.mu.Lock()
	delete(a.backoff, id)
	a.mu.Unlock()
}
func (a *Answerer) replyFailed(ctx context.Context, id, user int64) {
	a.mu.Lock()
	entry := a.backoff[id]
	entry.Failures++
	if entry.Failures > 16 {
		entry.Failures = 16
	}
	delay := time.Minute * time.Duration(1<<(entry.Failures-1))
	if delay > 30*time.Minute {
		delay = 30 * time.Minute
	}
	entry.At = a.Now().Add(delay)
	a.backoff[id] = entry
	a.mu.Unlock()
	if a.Notifier != nil {
		a.Notifier.Notify(ctx, bot.Message("ticket.reply.failed", id), user, nil)
	}
}
func Unanswered(t Ticket, p domain.TicketProgress) *TicketMessage {
	m := t.LastUser()
	if m == nil || max(p.LastAnsweredMessageID, p.LastSuppressedMessageID) >= m.ID || p.LastHumanReplyMessageID > m.ID {
		return nil
	}
	if t.Awaits() {
		return m
	}
	// A user message can arrive while the bot is posting its previous answer.
	latest := t.Last()
	if t.Status != "answered" || !latest.Admin || p.LastBotReplyMessageID <= m.ID || latest.ID != p.LastBotReplyMessageID {
		return nil
	}
	for _, reply := range t.Messages {
		if reply.Admin && reply.ID > m.ID && reply.ID != p.LastBotReplyMessageID {
			return nil
		}
	}
	return m
}

// newFiles lists attachments of user messages that the bot has not handled yet.
func newFiles(t Ticket, p domain.TicketProgress, last *TicketMessage) []ticketFile {
	handled := max(p.LastAnsweredMessageID, p.LastSuppressedMessageID)
	var files []ticketFile
	for _, m := range t.Messages {
		if m.Admin || m.ID <= handled || m.ID > last.ID {
			continue
		}
		for _, a := range m.Attachments {
			files = append(files, ticketFile{message: m.ID, attachment: a})
		}
	}
	return files
}

type ticketFile struct {
	message    int64
	attachment Attachment
}

func (a *Answerer) postAnswer(ctx context.Context, t Ticket, message int64, text string) *PostedReply {
	return a.Client.ReplyTo(ctx, t.ID, message, text)
}

func (a *Answerer) operatorActive(ctx context.Context, t Ticket, p domain.TicketProgress, last *TicketMessage, user int64) (bool, error) {
	now := a.Now()
	// When an accepted bot reply has no ID, its entry may look like a human reply.
	if p.LastAnsweredMessageID <= p.LastBotReplyMessageID {
		var latest TicketMessage
		for _, m := range t.Messages {
			if m.Admin && m.ID > p.LastBotReplyMessageID && m.ID >= p.LastHumanReplyMessageID && m.ID > latest.ID {
				latest = m
			}
		}
		at := latest.createdAt()
		if p.HumanReplyIsNew(latest.ID) {
			if at.IsZero() {
				at = now.UTC()
			}
			if e := a.Store.RecordHumanReply(ctx, t.ID, latest.ID, at); e != nil {
				return false, e
			}
			if now.Sub(at) < a.State.Suppression {
				a.State.RecordOperatorAt(user, at)
			}
		}
		if !at.IsZero() {
			p.LastHumanReplyAt = &at
		}
	}
	if a.State.OperatorActive(user) || p.HumanRecentlyActive(now, a.State.Suppression) {
		return true, nil
	}
	// A sweep may first see the user message after the operator's window has elapsed.
	arrived := last.createdAt()
	return p.LastHumanReplyAt != nil && !arrived.IsZero() && !arrived.Before(*p.LastHumanReplyAt) && p.HumanRecentlyActive(arrived, a.State.Suppression), nil
}
func (a *Answerer) handOffToOperator(ctx context.Context, t Ticket, p domain.TicketProgress, last *TicketMessage, u *telegram.User) (bool, error) {
	active, e := a.operatorActive(ctx, t, p, last, u.ID)
	if e != nil || !active {
		return false, e
	}
	text := bot.Message("ticket.suppressed", t.ID, t.Title, t.Question(last))
	if strings.TrimSpace(t.Question(last)) == "" {
		text = bot.Message("ticket.files", t.ID, t.Title, "")
	}
	if !a.mirror(ctx, t, u, text, true, newFiles(t, p, last)) {
		return true, nil
	}
	if e = a.Store.RecordSuppressedMessage(ctx, t.ID, last.ID); e != nil {
		return false, e
	}
	a.clear(t.ID)
	return true, nil
}

// mirror posts to the user's single support topic, which also holds their Telegram chat.
// The user key is the Telegram ID or, for an email-only account, the negated account ID.
func (a *Answerer) mirror(ctx context.Context, t Ticket, u *telegram.User, text string, escalate bool, files []ticketFile) bool {
	if a.Forwarder == nil {
		return false
	}
	topic := a.Forwarder.Forward(ctx, u.ID, nil, u, text, escalate, 0)
	if topic == 0 {
		return false
	}
	for _, f := range files {
		if a.Forwarder.Sender.TicketMedia(ctx, a.Forwarder.Group, topic, a.Client.AttachmentMedia(t.ID, f.message, f.attachment), "") == 0 {
			a.Forwarder.Sender.Send(ctx, a.Forwarder.Group, topic, 0, bot.Message("ticket.file.failed", f.attachment.Name))
		}
	}
	return true
}
func (a *Answerer) reconcile(ctx context.Context, id, answered int64) {
	t := a.Client.GetTicket(ctx, id)
	if t != nil {
		u := t.LastUser()
		if u != nil && u.ID > answered {
			a.markRerun(id)
		}
	}
}
func (a *Answerer) replyStillCurrent(ctx context.Context, id, messageID int64, u *telegram.User) (bool, error) {
	fresh := a.Client.GetTicket(ctx, id)
	if fresh == nil {
		return false, nil
	}
	p, e := a.Store.TicketProgress(ctx, fresh.ID)
	if e != nil {
		return false, e
	}
	last := Unanswered(*fresh, p)
	if last == nil {
		a.clear(id)
		return false, nil
	}
	if last.ID > messageID {
		a.markRerun(id)
	}
	if last.ID != messageID {
		return false, nil
	}
	handedOff, e := a.handOffToOperator(ctx, *fresh, p, last, u)
	return !handedOff && e == nil, e
}
func (a *Answerer) answer(ctx context.Context, id int64) error {
	ticket := a.Client.GetTicket(ctx, id)
	if ticket == nil {
		a.clear(id)
		return nil
	}
	t := *ticket
	p, e := a.Store.TicketProgress(ctx, t.ID)
	if e != nil {
		return e
	}
	last := Unanswered(t, p)
	if last == nil {
		a.clear(id)
		return nil
	}
	lookup := a.Client.Resolve(ctx, t.UserID)
	if !lookup.Known {
		return nil
	}
	u := lookup.User
	u.ID = -t.UserID
	if lookup.TelegramID != nil && *lookup.TelegramID != 0 {
		u.ID = *lookup.TelegramID
	}
	if a.Channels != nil {
		if e := a.Channels.SetSupportChannel(ctx, u.ID, t.ID); e != nil {
			return e
		}
	}
	handedOff, e := a.handOffToOperator(ctx, t, p, last, &u)
	if e != nil || handedOff {
		return e
	}
	files := newFiles(t, p, last)
	question := t.Question(last)
	// Attachments without words go straight to the operator.
	if strings.TrimSpace(question) == "" && len(files) > 0 {
		if !a.mirror(ctx, t, &u, bot.Message("ticket.files", t.ID, t.Title, ""), true, files) {
			return nil
		}
		_ = a.Client.Priority(ctx, t.ID, "high")
		return a.Store.RecordSuppressedMessage(ctx, t.ID, last.ID)
	}
	if a.backingOff(id) || !a.Rate.Acquire(u.ID) {
		return nil
	}
	if strings.TrimSpace(question) == "" {
		current, e := a.replyStillCurrent(ctx, t.ID, last.ID, &u)
		if e != nil || !current {
			return e
		}
		posted := a.postAnswer(ctx, t, last.ID, bot.Message("ticket.nothing.to.answer"))
		if posted == nil {
			a.replyFailed(ctx, t.ID, u.ID)
			return nil
		}
		if posted.Superseded {
			a.reconcile(ctx, t.ID, last.ID)
			return nil
		}
		if e = a.Store.RecordTicketReply(ctx, t.ID, posted.MessageID, &last.ID); e != nil {
			return e
		}
		a.clear(t.ID)
		a.reconcile(ctx, t.ID, last.ID)
		a.mirror(ctx, t, &u, bot.Message("ticket.nothing.mirror", t.ID, t.Title), true, files)
		return nil
	}
	reply, e := a.LLM.Chat(domain.WithCabinetTicket(ctx), question, u.ID)
	if e != nil {
		if ctx.Err() == nil && a.mirror(ctx, t, &u, bot.Message("support.peipivo.pending", t.ID, t.Title, question), true, files) {
			if recordErr := a.Store.RecordSuppressedMessage(ctx, t.ID, last.ID); recordErr != nil {
				return recordErr
			}
		}
		return e
	}
	answer := bot.StripMarker(reply.Text)
	if answer == "" {
		answer = bot.Message("ticket.llm.empty")
	}
	escalate := bot.Escalate(question, reply.Text)
	note := ""
	if escalate {
		note = bot.Message("ticket.escalation.note")
	}
	answer = bot.Truncate(answer, MaxReplyLength-len([]rune(note)))
	current, e := a.replyStillCurrent(ctx, t.ID, last.ID, &u)
	if e != nil || !current {
		return e
	}
	posted := a.postAnswer(ctx, t, last.ID, answer+note)
	if posted == nil {
		a.replyFailed(ctx, t.ID, u.ID)
		return nil
	}
	if posted.Superseded {
		a.reconcile(ctx, t.ID, last.ID)
		return nil
	}
	if e = a.Store.RecordTicketReply(ctx, t.ID, posted.MessageID, &last.ID); e != nil {
		return e
	}
	a.clear(t.ID)
	a.State.RecordQuery(u.ID, question, reply.FAQContext)
	a.reconcile(ctx, t.ID, last.ID)
	if escalate {
		_ = a.Client.Priority(ctx, t.ID, "high")
	}
	a.mirror(ctx, t, &u, bot.Message("ticket.mirror", t.ID, t.Title, question, answer), escalate, files)
	if a.Gaps != nil && strings.TrimSpace(question) != "" {
		return a.Gaps.Evaluate(ctx, question, u.ID, reply.Text, reply.FAQContext)
	}
	return nil
}
func (a *Answerer) Sweep(ctx context.Context, limit int) {
	ids := a.Client.List(ctx, limit)
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			a.Schedule(id)
		}
	}
}

type Relay struct {
	Client RelayAPI
	Store  domain.Store
	State  *bot.ConversationState
}

// ReplyMessage posts an operator's topic message with its files to the ticket.
func (r *Relay) ReplyMessage(ctx context.Context, ticket, user int64, text string, files []bot.OperatorFile) bool {
	var ids []string
	for _, f := range files {
		id, e := r.Client.Upload(ctx, f.Name, f.Data)
		if e != nil {
			return false
		}
		ids = append(ids, id)
	}
	posted := r.Client.ReplyWith(ctx, ticket, text, ids)
	if posted == nil {
		return false
	}
	if posted.MessageID != nil {
		if e := r.Store.RecordHumanReply(ctx, ticket, *posted.MessageID, time.Now().UTC()); e != nil {
			diagnostics.Error(ctx, "Accepted operator reply state recording failed", e)
		}
	}
	r.State.RecordOperator(user)
	return true
}
