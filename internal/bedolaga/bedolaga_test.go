package bedolaga

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"supportbot/internal/bot"
	"supportbot/internal/diagnostics"
	"supportbot/internal/domain"
	"sync"
	"testing"
	"time"
)

type panelFixture struct {
	mu           sync.Mutex
	ticket       Ticket
	posts        int
	gets         int
	lookupCalls  int
	lookupStatus int
	telegramID   any
	onReply      func(*Ticket)
	replyStatus  int
}

func (f *panelFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/users/12":
		f.lookupCalls++
		if f.lookupStatus != 0 {
			w.WriteHeader(f.lookupStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"telegram_id": f.telegramID, "first_name": "Customer"})
	case strings.HasSuffix(r.URL.Path, "/reply"):
		f.posts++
		if f.replyStatus != 0 {
			w.WriteHeader(f.replyStatus)
			return
		}
		if f.onReply != nil {
			f.onReply(&f.ticket)
		}
		last := int64(100 + f.posts)
		f.ticket.Messages = append(f.ticket.Messages, TicketMessage{ID: last, Admin: true, Text: "answer"})
		f.ticket.Status = "answered"
		_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"id": last}})
	case r.URL.Path == "/tickets/7":
		f.gets++
		_ = json.NewEncoder(w).Encode(f.ticket)
	case r.URL.Path == "/tickets":
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 7}})
	default:
		io.WriteString(w, `{}`)
	}
}
func (f *panelFixture) replyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}
func newPanel(t *testing.T) (*panelFixture, *Client) {
	f := &panelFixture{ticket: Ticket{ID: 7, UserID: 12, Title: "issue", Status: "open", Messages: []TicketMessage{{ID: 10, Text: "question"}}}, telegramID: 5_000_000_042}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	return f, NewClient(server.URL, "test-only-key", server.Client())
}

type ticketProgressStore struct {
	domain.Store
	progress domain.TicketProgress
}

func (s *ticketProgressStore) TicketProgress(context.Context, int64) (domain.TicketProgress, error) {
	return s.progress, nil
}
func (s *ticketProgressStore) PendingMediaTicketIDs(context.Context, int) ([]int64, error) {
	return nil, nil
}
func (s *ticketProgressStore) RecordHumanReply(_ context.Context, _, id int64, at time.Time) error {
	s.progress.LastHumanReplyMessageID = id
	s.progress.LastHumanReplyAt = &at
	return nil
}
func (s *ticketProgressStore) RecordSuppressedMessage(_ context.Context, _, id int64) error {
	s.progress.LastSuppressedMessageID = max(s.progress.LastSuppressedMessageID, id)
	return nil
}
func (s *ticketProgressStore) RecordTicketReply(_ context.Context, _ int64, reply, answered *int64) error {
	if reply != nil {
		s.progress.LastBotReplyMessageID = *reply
	}
	if answered != nil {
		s.progress.LastAnsweredMessageID = *answered
	}
	return nil
}

type ticketModel struct {
	domain.LLM
	questions []string
	onChat    func()
}

func (m *ticketModel) Chat(_ context.Context, question string, _ int64) (domain.Reply, error) {
	m.questions = append(m.questions, question)
	if m.onChat != nil {
		m.onChat()
	}
	return domain.Reply{Text: "bot reply"}, nil
}

func newTicketAnswerer(c TicketAPI, store domain.Store, model domain.LLM, now time.Time) *Answerer {
	state := bot.NewConversationState(30*time.Minute, time.Hour)
	state.Now = func() time.Time { return now }
	a := NewAnswerer(context.Background(), c, model, store, bot.NewRateLimiter(), nil, nil, nil, state, 1)
	a.Now = state.Now
	return a
}

func TestSweepDoesNotReplayMessageHandedToOperator(t *testing.T) {
	ctx := context.Background()
	panel, client := newPanel(t)
	store := &ticketProgressStore{}
	model := &ticketModel{}
	now := time.Date(2026, 11, 28, 10, 24, 0, 0, time.UTC)
	answerer := newTicketAnswerer(client, store, model, now)
	answerer.State.RecordOperator(5_000_000_042)
	answerer.Handle(ctx, 7)
	if got := store.progress.LastSuppressedMessageID; got != 10 {
		t.Fatalf("suppressed message ID = %d, want 10", got)
	}

	afterPause := now.Add(31 * time.Minute)
	restarted := newTicketAnswerer(client, store, model, afterPause)
	restarted.Sweep(ctx, 50)
	restarted.Drain(ctx)
	if posts := panel.replyCount(); len(model.questions) != 0 || posts != 0 {
		t.Fatalf("old message retried after restart: questions %q, replies %d", model.questions, posts)
	}

	panel.mu.Lock()
	panel.ticket.Messages = append(panel.ticket.Messages, TicketMessage{ID: 11, Text: "new question"})
	panel.mu.Unlock()
	next := newTicketAnswerer(client, store, model, afterPause)
	next.Handle(ctx, 7)
	if posts := panel.replyCount(); len(model.questions) != 1 || model.questions[0] != "new question" || posts != 1 {
		t.Fatalf("expected one reply to the new message, got questions %q, replies %d", model.questions, posts)
	}
}

func TestTicketSweepUsesTimeOfOperatorReply(t *testing.T) {
	operatorAt := time.Date(2026, 11, 28, 10, 24, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		followUpDelay time.Duration
		wantReplies   int
	}{
		{"sent during the pause", time.Minute, 0},
		{"sent after the pause", 30 * time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			panel, client := newPanel(t)
			panel.mu.Lock()
			panel.ticket.Messages = append(panel.ticket.Messages,
				TicketMessage{ID: 11, Admin: true, CreatedAt: operatorAt.Format(time.RFC3339)},
				TicketMessage{ID: 12, Text: "follow-up", CreatedAt: operatorAt.Add(tc.followUpDelay).Format(time.RFC3339)},
			)
			panel.mu.Unlock()
			store := &ticketProgressStore{}
			model := &ticketModel{}
			answerer := newTicketAnswerer(client, store, model, operatorAt.Add(31*time.Minute))
			answerer.Handle(context.Background(), 7)
			if posts := panel.replyCount(); len(model.questions) != tc.wantReplies || posts != tc.wantReplies {
				t.Fatalf("questions %q, replies %d, want %d", model.questions, posts, tc.wantReplies)
			}
		})
	}
}

func TestUnansweredDoesNotReopenOperatorReplyAfterBotPost(t *testing.T) {
	progress := domain.TicketProgress{LastAnsweredMessageID: 8, LastBotReplyMessageID: 11}
	ticket := Ticket{Status: "answered", Messages: []TicketMessage{{ID: 10}, {ID: 11, Admin: true}}}
	if m := Unanswered(ticket, progress); m == nil || m.ID != 10 {
		t.Fatalf("user message received during bot POST was lost: %+v", m)
	}
	ticket.Messages = append(ticket.Messages, TicketMessage{ID: 12, Admin: true})
	if m := Unanswered(ticket, progress); m != nil {
		t.Fatalf("operator already responded in the ticket, got unanswered message %+v", m)
	}
	ticket.Messages = ticket.Messages[:2]
	progress.LastHumanReplyMessageID = 12
	if m := Unanswered(ticket, progress); m != nil {
		t.Fatalf("stored operator reply must cover a stale ticket response, got %+v", m)
	}
}

func TestBotDropsReplyWhenOperatorRespondsDuringGeneration(t *testing.T) {
	panel, client := newPanel(t)
	store := &ticketProgressStore{}
	model := &ticketModel{onChat: func() {
		panel.mu.Lock()
		defer panel.mu.Unlock()
		panel.ticket.Status = "answered"
		panel.ticket.Messages = append(panel.ticket.Messages, TicketMessage{ID: 11, Admin: true})
	}}
	answerer := newTicketAnswerer(client, store, model, time.Now())
	answerer.Handle(context.Background(), 7)
	if posts := panel.replyCount(); len(model.questions) != 1 || posts != 0 {
		t.Fatalf("expected the generated reply to be discarded, got questions %q, replies %d", model.questions, posts)
	}
}

func TestReplyIsSentOnceAfterGatewayFailureAndAcceptedNoID(t *testing.T) {
	for _, response := range []struct {
		status   int
		body     string
		accepted bool
	}{{502, `{}`, false}, {201, `{"accepted":true}`, true}, {200, `invalid json`, true}} {
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(response.status)
			io.WriteString(w, response.body)
		}))
		client := NewClient(server.URL, "test", server.Client())
		posted := client.Reply(context.Background(), 7, "answer")
		server.Close()
		if calls != 1 || (posted != nil) != response.accepted {
			t.Fatalf("duplicate or lost accepted write: %d %+v", calls, posted)
		}
		if posted != nil && posted.MessageID != nil {
			t.Fatal("fabricated reply ID")
		}
	}
}
func TestLookupNullVsErrorAndOriginValidation(t *testing.T) {
	panel, client := newPanel(t)
	panel.lookupStatus = 502
	if client.Resolve(context.Background(), 12).Known {
		t.Fatal("502 treated known")
	}
	panel.lookupStatus = 0
	panel.telegramID = nil
	if v := client.Resolve(context.Background(), 12); !v.Known || v.TelegramID != nil {
		t.Fatal("null account lost")
	}
	panel.telegramID = 123
	if v := client.Resolve(context.Background(), 12); v.TelegramID == nil || *v.TelegramID != 123 {
		t.Fatal("failed/null lookup wrongly cached")
	}
	client.BaseURL = "https://panel.test/prefix"
	if client.ResolveMediaURL("media/file") != "https://panel.test/prefix/media/file" {
		t.Fatal("base path lost")
	}
	for _, raw := range []string{"http://panel.test/file", "https://other.test/file", "https://panel.test:444/file"} {
		if client.ResolveMediaURL(raw) != "" {
			t.Fatalf("unsafe media origin %s", raw)
		}
	}
}
func TestWebhookMalformedAndSignatureRejection(t *testing.T) {
	s := &scheduleStub{}
	handler := Webhook(s, "secret")
	for _, item := range []struct {
		body, event, signature string
		status                 int
	}{{`{"ticket_id":7}`, "ticket.created", "bad", 403}, {`[]`, "ticket.created", "", 403}} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(item.body))
		r.Header.Set("X-Webhook-Event", item.event)
		r.Header.Set("X-Webhook-Signature", item.signature)
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != item.status {
			t.Fatal(w.Code)
		}
	}
	if len(s.ids) != 0 {
		t.Fatal("invalid webhook scheduled")
	}
	handler = Webhook(s, "")
	for _, body := range []string{`[]`, `null`, `{"ticket_id":"no"}`, `broken`} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header.Set("X-Webhook-Event", "ticket.created")
		handler(w, r)
		if w.Code != 400 {
			t.Fatalf("body %s status %d", body, w.Code)
		}
	}
}

type scheduleStub struct{ ids []int64 }

func (s *scheduleStub) Schedule(id int64) { s.ids = append(s.ids, id) }

func TestPythonTicketQuestionAndNullNormalization(t *testing.T) {
	raw, e := os.ReadFile("../bot/testdata/python_runtime.json")
	if e != nil {
		t.Fatal(e)
	}
	var fixture struct {
		Tickets []struct {
			Input      Ticket
			Question   string
			Awaits     bool
			LastUserID *int64 `json:"last_user_id"`
		}
	}
	if e = json.Unmarshal(raw, &fixture); e != nil {
		t.Fatal(e)
	}
	for _, c := range fixture.Tickets {
		if c.Input.Question(c.Input.Last()) != c.Question || c.Input.Awaits() != c.Awaits {
			t.Errorf("question/status mismatch input%+v expected%q", c.Input, c.Question)
		}
		user := c.Input.LastUser()
		if (user == nil) != (c.LastUserID == nil) || (user != nil && user.ID != *c.LastUserID) {
			t.Error("latest user mismatch")
		}
	}
}
func TestBedolagaDiagnosticsRespectLevelAndSecrets(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, diagnostics.TraceLevel} {
		t.Run(level.String(), func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level})))
			defer slog.SetDefault(previous)
			diagnostics.Register("bedolaga-secret-sentinel")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"private-panel-response","api_key":"bedolaga-secret-sentinel"}`)
			}))
			defer server.Close()
			client := NewClient(server.URL, "bedolaga-secret-sentinel", server.Client())
			ctx := diagnostics.WithCorrelation(context.Background(), "ticket-correlation")
			client.Reply(ctx, 7, "private-ticket-question")
			out := logs.String()
			if !strings.Contains(out, "Bedolaga HTTP request failed") || !strings.Contains(out, "ticket-correlation") {
				t.Fatal("failure/correlation absent")
			}
			if strings.Contains(out, "bedolaga-secret-sentinel") {
				t.Fatal("secret leak")
			}
			if level == slog.LevelInfo && (strings.Contains(out, "private-ticket-question") || strings.Contains(out, "private-panel-response")) {
				t.Fatal("INFO private leak")
			}
			if level == diagnostics.TraceLevel && (!strings.Contains(out, "private-ticket-question") || !strings.Contains(out, "request_id")) {
				t.Fatal("TRACE body/request absent")
			}
		})
	}
}

func TestPeipivoAutoReplyTargetsLatestMessage(t *testing.T) {
	type reply struct {
		Text     string `json:"message_text"`
		Expected int64  `json:"expected_message_id"`
	}
	posted := make(chan reply, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tickets/7":
			_ = json.NewEncoder(w).Encode(Ticket{ID: 7, UserID: 12, Source: "peipivo", Status: "open", Messages: []TicketMessage{{ID: 10, Text: "question"}}})
		case "/users/12":
			io.WriteString(w, `{"telegram_id":5000000042}`)
		case "/tickets/7/reply":
			var input reply
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			posted <- input
			w.WriteHeader(http.StatusConflict)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := NewClient(server.URL, "fixture", server.Client())
	store := &ticketProgressStore{}
	answerer := newTicketAnswerer(client, store, &ticketModel{}, time.Now())
	answerer.Handle(t.Context(), 7)
	select {
	case input := <-posted:
		if input.Expected != 10 || input.Text != "bot reply" {
			t.Fatalf("auto reply did not target the latest user message: %+v", input)
		}
	default:
		t.Fatal("auto reply was not attempted")
	}
	if store.progress.LastAnsweredMessageID != 0 || answerer.backingOff(7) {
		t.Fatal("superseded auto reply was recorded as sent or failed")
	}
}
