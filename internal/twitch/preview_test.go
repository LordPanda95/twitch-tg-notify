package twitch

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"testing"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const testThumbnail = "https://static-cdn.jtvnw.net/previews-ttv/live_user_my_channel-{width}x{height}.jpg"

func encode(t *testing.T, f func(io.Writer, image.Image) error) string {
	t.Helper()
	var buf bytes.Buffer
	if err := f(&buf, image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black})); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func jpegImage(t *testing.T) string {
	return encode(t, func(w io.Writer, m image.Image) error { return jpeg.Encode(w, m, nil) })
}

func TestPreview(t *testing.T) {
	for name, body := range map[string]string{"jpeg": jpegImage(t), "png": encode(t, png.Encode)} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathPreview] = sequence(reply(503, ""), reply(200, body))
			got, err := f.client.Preview(t.Context(), testThumbnail)
			if err != nil || string(got) != body {
				t.Fatalf("got %d bytes, %v", len(got), err)
			}
			if h := f.last(pathPreview).header; h.Get("Authorization") != "" || h.Get("Client-Id") != "" {
				t.Error("credentials were sent to the CDN")
			}
			f.checkHealth()
		})
	}
}

func TestPreviewRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		f := newFake(t)
		f.handlers[pathPreview] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://static-cdn.jtvnw.net/ttv-static/404_preview-1280x720.jpg")
			w.WriteHeader(status)
		}
		_, err := f.client.Preview(t.Context(), testThumbnail)
		if !errors.Is(err, domain.ErrPreviewNotReady) || len(f.calls) != 1 {
			t.Errorf("%d: %d requests, %v", status, len(f.calls), err)
		}
	}
}

func TestPreviewAddress(t *testing.T) {
	f := newFake(t)
	for _, address := range []string{
		"",
		"http://static-cdn.jtvnw.net/a.jpg",
		"//static-cdn.jtvnw.net/a.jpg",
		"https:static-cdn.jtvnw.net/a.jpg",
		"https://example.com/a.jpg",
		"https://static-cdn.jtvnw.net.example.com/a.jpg",
		"https://a.static-cdn.jtvnw.net/a.jpg",
		"https://static-cdn.jtvnw.net:443/a.jpg",
		"https://static-cdn.jtvnw.net:8443/a.jpg",
		"https://user@static-cdn.jtvnw.net/a.jpg",
		"https://static-cdn.jtvnw.net@example.com/a.jpg",
		"https://example.com#@static-cdn.jtvnw.net/a.jpg",
		"https://127.0.0.1/a.jpg",
		"file:///etc/passwd",
		"https://static-cdn.jtvnw.net/%zz",
	} {
		_, err := f.client.Preview(t.Context(), address)
		if err == nil {
			t.Errorf("%q was accepted", address)
			continue
		}
		f.checkError(err)
	}
	if len(f.calls) != 0 {
		t.Errorf("unexpected requests: %v", f.calls)
	}
}

func TestPreviewContent(t *testing.T) {
	picture := jpegImage(t)
	padding := func(size int) string { return picture + string(make([]byte, size-len(picture))) }
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"largest":   {padding(maxImageSize), true},
		"oversize":  {padding(maxImageSize + 1), false},
		"empty":     {"", false},
		"html":      {"<html>" + remoteText, false},
		"gif":       {encode(t, func(w io.Writer, m image.Image) error { return gif.Encode(w, m, nil) }), false},
		"truncated": {picture[:10], false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathPreview] = reply(200, tc.body)
			got, err := f.client.Preview(t.Context(), testThumbnail)
			if tc.ok {
				if err != nil || len(got) != len(tc.body) {
					t.Errorf("got %d bytes, %v", len(got), err)
				}
				return
			}
			f.checkError(err)
			if got != nil || len(f.calls) != 1 {
				t.Errorf("got %d bytes, %d requests", len(got), len(f.calls))
			}
		})
	}
}

func TestPreviewUnavailable(t *testing.T) {
	f := newFake(t)
	f.handlers[pathPreview] = reply(500, remoteText)
	_, err := f.client.Preview(t.Context(), testThumbnail)
	f.checkError(err)
	if !errors.Is(err, domain.ErrTemporary) || errors.Is(err, domain.ErrPreviewNotReady) {
		t.Errorf("got %v", err)
	}
	f.checkHealth()
}
