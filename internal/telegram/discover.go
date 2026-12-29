package telegram

import (
	"context"
	"errors"
	"time"
)

// DiscoverChat waits up to three minutes for someone to message the bot in a
// private chat, and returns the first chat that accept agrees to. Tell the user
// to send /start before calling it.
func (b *Bot) DiscoverChat(ctx context.Context, accept func(who string, chat int64) bool) (int64, error) {
	var offset int64
	if old, err := b.GetUpdates(ctx, -1, 0); err == nil && len(old) > 0 {
		offset = old[len(old)-1].UpdateID + 1 // only messages from now on
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		ups, err := b.GetUpdates(ctx, offset, 20)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			time.Sleep(2 * time.Second)
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			if u.Message == nil || u.Message.Chat.Type != "private" || u.Message.From == nil {
				continue
			}
			who := u.Message.From.Username
			if who == "" {
				who = u.Message.From.First
			}
			if accept(who, u.Message.Chat.ID) {
				_, _ = b.GetUpdates(ctx, offset, 0) // acknowledge, so nobody handles it again
				return u.Message.Chat.ID, nil
			}
		}
	}
	return 0, errors.New("no message received")
}
