// Package telegram is the minimal Telegram Bot API client shared by the agent
// and the watchdog (no third-party SDK: small audit surface for a root daemon).
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// API is the Bot API base URL. Tests and self-hosted Bot API servers change it.
var API = "https://api.telegram.org"

// Bot is a minimal Telegram Bot API client.
type Bot struct {
	Token  string
	Client *http.Client
}

// New returns a client with sane timeouts for long polling.
func New(token string) *Bot {
	return &Bot{Token: token, Client: &http.Client{Timeout: 70 * time.Second}}
}

// APIError is a Telegram API error response.
type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// Call invokes a Bot API method with a JSON body and decodes result into out.
func (b *Bot) Call(ctx context.Context, method string, params any, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, API+"/bot"+b.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.Client.Do(req)
	if err != nil {
		// never leak the token via url.Error
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("telegram %s: %v", method, ue.Err)
		}
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d: bad response", method, resp.StatusCode)
	}
	if !env.OK {
		return &APIError{Method: method, Code: env.ErrorCode, Description: env.Description, RetryAfter: env.Parameters.RetryAfter}
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// InlineButton is an inline keyboard button.
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

// Keyboard is an inline keyboard (rows of buttons).
type Keyboard [][]InlineButton

// SendOptions tunes a sendMessage call.
type SendOptions struct {
	Keyboard Keyboard
	Silent   bool
	ReplyTo  int64
	Plain    bool // the text is not HTML
}

// Message is the subset of a Telegram message Sentinel uses.
type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from"`
	Chat      Chat   `json:"chat"`
	Date      int64  `json:"date"`
	Text      string `json:"text"`
}

// User is a Telegram user.
type User struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
	First    string `json:"first_name"`
}

// Chat is a Telegram chat.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// CallbackQuery is an inline button press.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Update is one getUpdates item.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// Send sends an HTML-formatted message, retrying once on rate limiting.
func (b *Bot) Send(ctx context.Context, chatID int64, text string, o SendOptions) (*Message, error) {
	p := map[string]any{
		"chat_id":                  chatID,
		"text":                     truncate(text, 4000),
		"disable_web_page_preview": true,
		"disable_notification":     o.Silent,
	}
	if !o.Plain {
		p["parse_mode"] = "HTML"
	}
	if len(o.Keyboard) > 0 {
		p["reply_markup"] = map[string]any{"inline_keyboard": o.Keyboard}
	}
	if o.ReplyTo != 0 {
		p["reply_parameters"] = map[string]any{"message_id": o.ReplyTo, "allow_sending_without_reply": true}
	}
	var m Message
	err := b.Call(ctx, "sendMessage", p, &m)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == 429 && ae.RetryAfter > 0 && ae.RetryAfter < 60 {
		select {
		case <-time.After(time.Duration(ae.RetryAfter) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		err = b.Call(ctx, "sendMessage", p, &m)
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// EditText replaces a message's text (and removes its keyboard unless given).
func (b *Bot) EditText(ctx context.Context, chatID, msgID int64, html string, kb Keyboard) error {
	p := map[string]any{
		"chat_id":                  chatID,
		"message_id":               msgID,
		"text":                     truncate(html, 4000),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if kb == nil {
		kb = Keyboard{}
	}
	p["reply_markup"] = map[string]any{"inline_keyboard": kb}
	err := b.Call(ctx, "editMessageText", p, nil)
	var ae *APIError
	if errors.As(err, &ae) && strings.Contains(ae.Description, "message is not modified") {
		return nil
	}
	return err
}

// AnswerCallback acknowledges an inline button press.
func (b *Bot) AnswerCallback(ctx context.Context, id, text string) error {
	return b.Call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text}, nil)
}

// DeleteMessage deletes a message (used to scrub PIN replies).
func (b *Bot) DeleteMessage(ctx context.Context, chatID, msgID int64) error {
	return b.Call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": msgID}, nil)
}

// GetUpdates long-polls for updates after offset.
func (b *Bot) GetUpdates(ctx context.Context, offset int64, timeoutS int) ([]Update, error) {
	var ups []Update
	err := b.Call(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         timeoutS,
		"allowed_updates": []string{"message", "callback_query"},
	}, &ups)
	return ups, err
}

// GetMe validates the token.
func (b *Bot) GetMe(ctx context.Context) (*User, error) {
	var u User
	if err := b.Call(ctx, "getMe", map[string]any{}, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// SetCommands registers the command menu shown in Telegram clients.
func (b *Bot) SetCommands(ctx context.Context, cmds [][2]string) error {
	list := make([]map[string]string, len(cmds))
	for i, c := range cmds {
		list[i] = map[string]string{"command": c[0], "description": c[1]}
	}
	return b.Call(ctx, "setMyCommands", map[string]any{"commands": list}, nil)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// avoid cutting inside an HTML tag or a multi-byte rune
	cut := s[:n]
	if i := strings.LastIndexByte(cut, '<'); i > strings.LastIndexByte(cut, '>') {
		cut = cut[:i]
	}
	for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
		cut = cut[:len(cut)-1]
	}
	if len(cut) > 0 && cut[len(cut)-1] >= 0xC0 {
		cut = cut[:len(cut)-1]
	}
	return cut + "\n…(truncated)"
}
