package peipivo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"supportbot/internal/bot"
	"supportbot/internal/diagnostics"
	"supportbot/internal/domain"
	"supportbot/internal/telegram"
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
	topic    int64
	topicFor []int64
	channels map[int64]int64
}

func (s *ticketProgressStore) SupportChannel(_ context.Context, user int64) (int64, error) {
	return s.channels[user], nil
}
func (s *ticketProgressStore) SetSupportChannel(_ context.Context, user, ticket int64) error {
	if s.channels == nil {
		s.channels = map[int64]int64{}
	}
	s.channels[user] = ticket
	return nil
}

func (s *ticketProgressStore) TicketProgress(context.Context, int64) (domain.TicketProgress, error) {
	return s.progress, nil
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

func (s *ticketProgressStore) TopicByUser(_ context.Context, user int64) (*domain.Topic, error) {
	s.topicFor = append(s.topicFor, user)
	if s.topic == 0 {
		return nil, nil
	}
	return &domain.Topic{TopicID: s.topic}, nil
}
func (s *ticketProgressStore) SaveTopic(_ context.Context, t domain.Topic) error {
	s.topic = t.TopicID
	return nil
}

// topicAPI accepts every Telegram call and creates forum topic 99.
type topicAPI struct {
	telegram.API
	mu      sync.Mutex
	texts   []string
	uploads []string
}

func (a *topicAPI) Upload(_ context.Context, method string, fields map[string]string, _, filename string, content io.Reader, out any) error {
	data, _ := io.ReadAll(content)
	a.mu.Lock()
	a.uploads = append(a.uploads, method+":"+fields["message_thread_id"]+":"+filename+":"+string(data))
	a.mu.Unlock()
	return json.Unmarshal([]byte(`{"message_id":5}`), out)
}

func (a *topicAPI) Call(_ context.Context, method string, payload, out any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if m, ok := payload.(map[string]any); ok && method == "sendMessage" {
		a.texts = append(a.texts, fmt.Sprint(m["text"]))
	}
	result := map[string]any{"message_id": 1, "message_thread_id": 99}
	if out != nil {
		b, _ := json.Marshal(result)
		return json.Unmarshal(b, out)
	}
	return nil
}

type ticketModel struct {
	domain.LLM
	questions   []string
	fromCabinet bool
	onChat      func()
}

func (m *ticketModel) Chat(ctx context.Context, question string, _ int64) (domain.Reply, error) {
	m.fromCabinet = domain.IsCabinetTicket(ctx)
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
	api := &topicAPI{}
	answerer := newTicketAnswerer(client, store, model, now)
	answerer.Forwarder = &bot.Forwarder{Sender: telegram.NewSender(api), Store: store, Group: -100}
	// The ticket shares the operator state of the user's Telegram conversation.
	answerer.State.RecordOperator(5_000_000_042)
	answerer.Handle(ctx, 7)
	if got := store.progress.LastSuppressedMessageID; got != 10 {
		t.Fatalf("suppressed message ID = %d, want 10", got)
	}
	if len(api.texts) != 1 || !strings.Contains(api.texts[0], "с пользователем работает оператор") {
		t.Fatalf("handed-off question was not mirrored: %q", api.texts)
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
	if !model.fromCabinet {
		t.Error("the new ticket message did not identify the cabinet channel")
	}
	if posts := panel.replyCount(); len(model.questions) != 1 || model.questions[0] != "issue\n\nquestion\n\nnew question" || posts != 1 {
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
func TestLookupNullVsError(t *testing.T) {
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

func TestTicketQuestionJoinsLatestUserMessages(t *testing.T) {
	user := func(id int64, text string) TicketMessage { return TicketMessage{ID: id, Text: text} }
	for _, c := range []struct {
		ticket   Ticket
		question string
		awaits   bool
		lastUser int64
	}{
		{Ticket{Title: "Проблема оплаты", Status: "open", Messages: []TicketMessage{user(10, "уже третий раз")}}, "Проблема оплаты\n\nуже третий раз", true, 10},
		{Ticket{Title: "Оплата", Status: "pending", Messages: []TicketMessage{user(10, "Оплата не проходит")}}, "Оплата не проходит", true, 10},
		{Ticket{Title: "Не работает", Status: "open", Messages: []TicketMessage{user(10, "старый вопрос"), {ID: 11, Admin: true, Text: "ответ"}, user(12, "первое"), user(13, " "), user(14, "второе")}}, "Не работает\n\nпервое\n\nвторое", true, 14},
		{Ticket{Title: " ", Status: "open", Messages: []TicketMessage{user(10, "   ")}}, "", true, 10},
		{Ticket{Title: "closed", Status: "closed", Messages: []TicketMessage{user(10, "check")}}, "closed\n\ncheck", false, 10},
		{Ticket{Title: "Тема", Status: "open", Messages: []TicketMessage{user(1, "1"), user(2, "2"), user(3, "3"), user(4, "4"), user(5, "5")}}, "Тема\n\n2\n\n3\n\n4\n\n5", true, 5},
	} {
		last := c.ticket.LastUser()
		if last == nil || last.ID != c.lastUser || c.ticket.Question(last) != c.question || c.ticket.Awaits() != c.awaits {
			t.Errorf("ticket %+v: last %+v, question %q, awaits %v", c.ticket, last, c.ticket.Question(last), c.ticket.Awaits())
		}
	}
	if (Ticket{Status: "answered", Messages: []TicketMessage{{ID: 10, Admin: true, Text: "reply"}}}).LastUser() != nil {
		t.Error("operator reply treated as a user message")
	}
}
func TestTicketDiagnosticsRespectLevelAndSecrets(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, diagnostics.TraceLevel} {
		t.Run(level.String(), func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level})))
			defer slog.SetDefault(previous)
			diagnostics.Register("ticket-secret-sentinel")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"private-panel-response","api_key":"ticket-secret-sentinel"}`)
			}))
			defer server.Close()
			client := NewClient(server.URL, "ticket-secret-sentinel", server.Client())
			ctx := diagnostics.WithCorrelation(context.Background(), "ticket-correlation")
			client.Reply(ctx, 7, "private-ticket-question")
			out := logs.String()
			if !strings.Contains(out, "Peipivo HTTP request failed") || !strings.Contains(out, "ticket-correlation") {
				t.Fatal("failure/correlation absent")
			}
			if strings.Contains(out, "ticket-secret-sentinel") {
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
			_ = json.NewEncoder(w).Encode(Ticket{ID: 7, UserID: 12, Status: "open", Messages: []TicketMessage{{ID: 10, Text: "question"}}})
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

func TestChatTicketSharesUserTopicAndHandsFilesToOperator(t *testing.T) {
	ctx := context.Background()
	panel, client := newPanel(t)
	panel.mu.Lock()
	panel.ticket.Title = ChatTitle
	panel.ticket.Messages = []TicketMessage{{ID: 10, Attachments: []Attachment{{Index: 0, Type: "photo", Name: "screen.jpg", Size: 3, MIME: "image/jpeg"}}}}
	panel.mu.Unlock()
	store := &ticketProgressStore{topic: 99}
	model := &ticketModel{}
	api := &topicAPI{}
	answerer := newTicketAnswerer(client, store, model, time.Now())
	answerer.Channels = store
	answerer.Forwarder = &bot.Forwarder{Sender: telegram.NewSender(api), Store: store, Group: -100}
	answerer.Handle(ctx, 7)
	if len(model.questions) != 0 || panel.replyCount() != 0 {
		t.Fatalf("the bot answered a message without words: %q", model.questions)
	}
	if store.progress.LastSuppressedMessageID != 10 || store.channels[5_000_000_042] != 7 {
		t.Fatalf("handoff state: %+v channels %v", store.progress, store.channels)
	}
	if len(store.topicFor) == 0 || store.topicFor[0] != 5_000_000_042 {
		t.Fatalf("ticket did not use the user's topic: %v", store.topicFor)
	}
	if len(api.texts) != 1 || !strings.Contains(api.texts[0], "вложения") || len(api.uploads) != 1 ||
		!strings.HasPrefix(api.uploads[0], "sendPhoto:99:screen.jpg:") {
		t.Fatalf("files were not forwarded to the topic: %q %q", api.texts, api.uploads)
	}

	// The chat title is not part of the question.
	panel.mu.Lock()
	panel.ticket.Messages = append(panel.ticket.Messages, TicketMessage{ID: 11, Text: "VPN не подключается"})
	panel.mu.Unlock()
	answerer.Handle(ctx, 7)
	if len(model.questions) != 1 || model.questions[0] != "VPN не подключается" {
		t.Fatalf("unexpected question: %q", model.questions)
	}
}

func TestRelayUploadsOperatorFilesBeforeReply(t *testing.T) {
	var uploaded, replied string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/attachments":
			file, header, err := r.FormFile("file")
			if err != nil || r.Header.Get("X-API-Key") != "test-only-key" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(file)
			uploaded = header.Filename + ":" + string(data)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "upload-1"})
		case "/tickets/7/reply":
			body, _ := io.ReadAll(r.Body)
			replied = string(body)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"id": 31}})
		}
	}))
	defer server.Close()
	store := &ticketProgressStore{}
	relay := &Relay{Client: NewClient(server.URL, "test-only-key", server.Client()), Store: store, State: bot.NewConversationState(time.Minute, time.Hour)}
	if !relay.ReplyMessage(context.Background(), 7, 42, "", []bot.OperatorFile{{Name: "guide.pdf", Data: []byte("%PDF")}}) {
		t.Fatal("reply failed")
	}
	if uploaded != "guide.pdf:%PDF" || !strings.Contains(replied, `"attachment_ids":["upload-1"]`) || store.progress.LastHumanReplyMessageID != 31 {
		t.Fatalf("unexpected relay calls: %q %q %+v", uploaded, replied, store.progress)
	}
}
