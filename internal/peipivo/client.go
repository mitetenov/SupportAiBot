package peipivo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"supportbot/internal/diagnostics"
	"supportbot/internal/telegram"
	"sync"
	"time"
)

const MaxReplyLength = 4000

type TicketMessage struct {
	ID        int64  `json:"id"`
	Text      string `json:"message_text"`
	Admin     bool   `json:"is_from_admin"`
	CreatedAt string `json:"created_at"`
}

func (m TicketMessage) createdAt() time.Time {
	if at, err := time.Parse(time.RFC3339Nano, m.CreatedAt); err == nil {
		return at
	}
	at, _ := time.Parse("2006-01-02T15:04:05", m.CreatedAt)
	return at
}

type Ticket struct {
	ID       int64           `json:"id"`
	UserID   int64           `json:"user_id"`
	Title    string          `json:"title"`
	Status   string          `json:"status"`
	Priority string          `json:"priority"`
	Messages []TicketMessage `json:"messages"`
}

func (t Ticket) Last() *TicketMessage {
	if len(t.Messages) == 0 {
		return nil
	}
	m := t.Messages[len(t.Messages)-1]
	return &m
}
func (t Ticket) LastUser() *TicketMessage {
	for i := len(t.Messages) - 1; i >= 0; i-- {
		if !t.Messages[i].Admin {
			m := t.Messages[i]
			return &m
		}
	}
	return nil
}
func OpenStatus(s string) bool { return s == "open" || s == "pending" }
func (t Ticket) Awaits() bool  { m := t.Last(); return m != nil && !m.Admin && OpenStatus(t.Status) }
func (t Ticket) Question(m *TicketMessage) string {
	text := ""
	if m != nil {
		// A user may split one question across several messages.
		var parts []string
		for i := len(t.Messages) - 1; i >= 0 && len(parts) < 4; i-- {
			message := t.Messages[i]
			if message.ID > m.ID {
				continue
			}
			if message.Admin {
				break
			}
			if part := strings.TrimSpace(message.Text); part != "" {
				parts = append(parts, part)
			}
		}
		slices.Reverse(parts)
		text = strings.Join(parts, "\n\n")
	}
	title := strings.TrimSpace(t.Title)
	if text == "" {
		return title
	}
	if title != "" && !strings.Contains(strings.ToLower(text), strings.ToLower(title)) {
		return title + "\n\n" + text
	}
	return text
}

type Lookup struct {
	Known      bool
	TelegramID *int64
	User       telegram.User
}
type PostedReply struct {
	MessageID  *int64
	Superseded bool
}
type Client struct {
	BaseURL, Key string
	HTTP         *http.Client
	mu           sync.Mutex
	lookups      map[int64]Lookup
}

func NewClient(base, key string, h *http.Client) *Client {
	if h == nil {
		h = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{BaseURL: strings.TrimRight(base, "/"), Key: key, HTTP: h, lookups: map[int64]Lookup{}}
}
func (c *Client) request(ctx context.Context, method, route string, payload any) (status int, data []byte, failure error) {
	ctx = diagnostics.WithRequest(diagnostics.WithOperation(ctx, "peipivo", method), diagnostics.NewID())
	diagnostics.Payload(ctx, "Peipivo HTTP request", map[string]any{"route": route, "body": payload})
	defer func() {
		if failure != nil || status >= 400 {
			diagnostics.Error(ctx, "Peipivo HTTP request failed", failure, "http_status", status)
		}
		diagnostics.Payload(ctx, "Peipivo HTTP response", data, "http_status", status)
	}()
	var body io.Reader
	if payload != nil {
		b, e := json.Marshal(payload)
		if e != nil {
			return 0, nil, e
		}
		body = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, method, c.BaseURL+route, body)
	if e != nil {
		return 0, nil, errors.New("invalid support API endpoint")
	}
	req.Header.Set("X-API-Key", c.Key)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := c.HTTP.Do(req)
	if e != nil {
		return 0, nil, errors.New("support API transport request failed")
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, b, e
}
func (c *Client) GetTicket(ctx context.Context, id int64) *Ticket {
	status, b, e := c.request(ctx, "GET", fmt.Sprintf("/tickets/%d", id), nil)
	if e != nil || status != 200 {
		return nil
	}
	var ticket Ticket
	if json.Unmarshal(b, &ticket) != nil || ticket.ID == 0 {
		diagnostics.Error(ctx, "Peipivo ticket response malformed", nil)
		return nil
	}
	return &ticket
}
func (c *Client) List(ctx context.Context, limit int) []int64 {
	ids := []int64{}
	for _, status := range []string{"open", "pending"} {
		route := fmt.Sprintf("/tickets?status=%s&limit=%d", status, limit)
		for after := int64(0); ; {
			pageRoute := route
			if after > 0 {
				pageRoute += fmt.Sprintf("&after=%d", after)
			}
			code, b, e := c.request(ctx, "GET", pageRoute, nil)
			if e != nil || code != 200 {
				break
			}
			var page struct {
				Items []struct {
					ID json.RawMessage `json:"id"`
				} `json:"items"`
				NextAfter int64 `json:"next_after"`
			}
			if json.Unmarshal(b, &page.Items) != nil && json.Unmarshal(b, &page) != nil {
				break
			}
			for _, row := range page.Items {
				if id, ok := parseID(row.ID); ok && id > 0 {
					ids = append(ids, id)
				}
			}
			if page.NextAfter <= after {
				break
			}
			after = page.NextAfter
		}
	}
	return ids
}
func parseID(b json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(b, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(b, &s) == nil {
		n, e := strconv.ParseInt(s, 10, 64)
		return n, e == nil
	}
	return 0, false
}
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
func (c *Client) postReply(ctx context.Context, id int64, payload any, guarded bool) *PostedReply {
	code, b, e := c.request(ctx, "POST", fmt.Sprintf("/tickets/%d/reply", id), payload)
	if e == nil && code == http.StatusConflict && guarded {
		return &PostedReply{Superseded: true}
	}
	if e != nil || (code != 200 && code != 201) {
		return nil
	}
	posted := &PostedReply{}
	var raw struct {
		Message struct {
			ID json.RawMessage `json:"id"`
		} `json:"message"`
	}
	if json.Unmarshal(b, &raw) == nil {
		if value, ok := parseID(raw.Message.ID); ok {
			posted.MessageID = &value
		}
	}
	if posted.MessageID == nil {
		diagnostics.Error(ctx, "Peipivo accepted reply omitted message ID", nil)
	}
	return posted
}
func (c *Client) Reply(ctx context.Context, id int64, text string) *PostedReply {
	return c.postReply(ctx, id, map[string]any{"message_text": truncate(text, MaxReplyLength)}, false)
}
func (c *Client) ReplyTo(ctx context.Context, id, expectedMessageID int64, text string) *PostedReply {
	return c.postReply(ctx, id, map[string]any{
		"message_text": truncate(text, MaxReplyLength), "expected_message_id": expectedMessageID,
	}, true)
}

func (c *Client) Priority(ctx context.Context, id int64, priority string) bool {
	for attempt := 0; attempt < 3; attempt++ {
		code, _, e := c.request(ctx, "POST", fmt.Sprintf("/tickets/%d/priority", id), map[string]any{"priority": priority})
		if e == nil && code == 200 {
			return true
		}
		if e == nil && code != 408 && code != 429 && code < 500 {
			return false
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Duration(1<<attempt) * 500 * time.Millisecond):
			}
		}
	}
	return false
}
func (c *Client) Resolve(ctx context.Context, id int64) Lookup {
	c.mu.Lock()
	cached, ok := c.lookups[id]
	c.mu.Unlock()
	if ok {
		return cached
	}
	code, b, e := c.request(ctx, "GET", fmt.Sprintf("/users/%d", id), nil)
	if e != nil || code != 200 {
		return Lookup{}
	}
	var profile map[string]json.RawMessage
	if json.Unmarshal(b, &profile) != nil || profile == nil {
		return Lookup{}
	}
	var u telegram.User
	_ = json.Unmarshal(b, &u)
	var email string
	_ = json.Unmarshal(profile["email"], &email)
	u.Email = strings.TrimSpace(email)
	u.Username = strings.TrimSpace(u.Username)
	u.FirstName = strings.TrimSpace(u.FirstName)
	u.LastName = strings.TrimSpace(u.LastName)
	r := Lookup{Known: true, User: u}
	raw := profile["telegram_id"]
	if len(raw) > 0 && string(raw) != "null" {
		v, valid := parseID(raw)
		if !valid {
			return Lookup{}
		}
		r.TelegramID = &v
		if v != 0 {
			c.mu.Lock()
			c.lookups[id] = r
			c.mu.Unlock()
		}
	}
	return r
}
