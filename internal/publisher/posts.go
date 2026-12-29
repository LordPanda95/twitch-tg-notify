package publisher

import (
	"bytes"
	"context"
	_ "embed" // the placeholder picture
	"errors"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const closedCaption = "Стрим завершён"

//go:embed placeholder.jpg
var placeholder []byte

// Posts implements domain.Publisher.
type Posts struct{ c *Client }

// Send publishes a post. It returns domain.ErrOutcomeUnknown if the request was
// sent but not confirmed, and never repeats such a request.
func (p *Posts) Send(ctx context.Context, chatID int64, post domain.Post, image domain.Image) (domain.PostRef, error) {
	id, err := p.c.send(ctx, "sendPhoto", chatID, uploadTimeout, func(ctx context.Context) (*models.Message, error) {
		params := &bot.SendPhotoParams{
			ChatID:    chatID,
			Caption:   post.CaptionHTML,
			ParseMode: models.ParseModeHTML,
		}
		if len(post.Keyboard) > 0 {
			params.ReplyMarkup = inlineKeyboard(post.Keyboard)
		}
		if image.FileID != "" {
			params.Photo = &models.InputFileString{Data: image.FileID}
		} else {
			params.Photo = &models.InputFileUpload{Filename: "stream.jpg", Data: bytes.NewReader(imageData(image))}
		}
		return p.c.bot.SendPhoto(ctx, params)
	})
	if err != nil {
		return domain.PostRef{}, err
	}
	return domain.PostRef{ChannelID: chatID, MessageID: id}, nil
}

// EditMedia replaces the picture, the caption and the buttons.
func (p *Posts) EditMedia(ctx context.Context, ref domain.PostRef, post domain.Post, image domain.Image) error {
	return p.c.call(ctx, request{
		method: "editMessageMedia", chatID: ref.ChannelID, timeout: uploadTimeout,
		do: func(ctx context.Context) error {
			media := &models.InputMediaPhoto{
				Media:     image.FileID,
				Caption:   post.CaptionHTML,
				ParseMode: models.ParseModeHTML,
			}
			if image.FileID == "" {
				media.Media = "attach://stream.jpg"
				media.MediaAttachment = bytes.NewReader(imageData(image))
			}
			_, err := p.c.bot.EditMessageMedia(ctx, &bot.EditMessageMediaParams{
				ChatID:      ref.ChannelID,
				MessageID:   int(ref.MessageID),
				Media:       media,
				ReplyMarkup: inlineKeyboard(post.Keyboard),
			})
			return err
		},
	})
}

// EditCaption replaces the caption and the buttons.
func (p *Posts) EditCaption(ctx context.Context, ref domain.PostRef, post domain.Post) error {
	return p.c.call(ctx, request{
		method: "editMessageCaption", chatID: ref.ChannelID, timeout: requestTimeout,
		do: func(ctx context.Context) error {
			_, err := p.c.bot.EditMessageCaption(ctx, &bot.EditMessageCaptionParams{
				ChatID:      ref.ChannelID,
				MessageID:   int(ref.MessageID),
				Caption:     post.CaptionHTML,
				ParseMode:   models.ParseModeHTML,
				ReplyMarkup: inlineKeyboard(post.Keyboard),
			})
			return err
		},
	})
}

// Remove deletes the post. If Telegram refuses, for example because the post is
// older than 48 hours, the post is marked as finished instead (FR-41).
func (p *Posts) Remove(ctx context.Context, ref domain.PostRef) (domain.RemoveResult, error) {
	err := p.c.Delete(ctx, ref.ChannelID, ref.MessageID)
	if err == nil {
		return domain.PostDeleted, nil
	}
	if !errors.Is(err, domain.ErrRejected) && !errors.Is(err, domain.ErrNoRights) {
		return "", err
	}
	// The right to delete may be missing while the right to edit is not.
	if err := p.EditCaption(ctx, ref, domain.Post{CaptionHTML: closedCaption}); err != nil {
		return "", err
	}
	return domain.PostClosed, nil
}

func imageData(image domain.Image) []byte {
	if len(image.JPEG) > 0 {
		return image.JPEG
	}
	return placeholder
}

// inlineKeyboard is never nil: an empty list of rows removes the buttons.
func inlineKeyboard(k domain.Keyboard) *models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(k))
	for _, row := range k {
		buttons := make([]models.InlineKeyboardButton, 0, len(row))
		for _, b := range row {
			buttons = append(buttons, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data, URL: b.URL})
		}
		rows = append(rows, buttons)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}
