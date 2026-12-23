package twitch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // preview format
	_ "image/png"  // preview format
	"net/url"
	"strings"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	previewHost  = "static-cdn.jtvnw.net"
	previewSize  = "1280x720"
	maxImageSize = 10 << 20
)

var errPreviewAddress = errors.New("preview address is not allowed")

// Preview implements domain.StreamSource. The address comes from outside, so
// only the Twitch CDN is allowed. No cache-busting parameter is added: the CDN
// makes a new screenshot every 5 minutes, which is the default update interval.
func (c *Client) Preview(ctx context.Context, thumbnailURL string) ([]byte, error) {
	address, err := previewAddress(thumbnailURL)
	if err != nil {
		return nil, fmt.Errorf("download preview: %w", err)
	}
	var data []byte
	err = c.send(ctx, request{url: address, limit: maxImageSize, cdn: true, decode: func(body []byte) error {
		data = body
		return checkImage(body)
	}})
	var status *statusError
	if errors.As(err, &status) && status.code >= 300 && status.code < 400 {
		return nil, domain.ErrPreviewNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("download preview: %w", err)
	}
	return data, nil
}

func previewAddress(thumbnailURL string) (string, error) {
	u, err := url.Parse(strings.ReplaceAll(thumbnailURL, "{width}x{height}", previewSize))
	// Host includes the port, so an explicit port is rejected too.
	if err != nil || u.Scheme != "https" || u.Host != previewHost || u.User != nil {
		return "", errPreviewAddress
	}
	return u.String(), nil
}

func checkImage(data []byte) error {
	// The format is compared because other packages may register more of them.
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return errors.New("preview is not an image")
	}
	return nil
}
