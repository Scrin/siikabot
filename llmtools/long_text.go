package llmtools

import (
	"context"
	"sync"
	"time"

	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

const (
	// longTextTTL is how long a long text is kept for its later parts
	longTextTTL = 5 * time.Minute
	// maxLongTexts is how many long texts are kept
	maxLongTexts = 20
)

// longTexts keeps the long texts tools read lately, such as an issue with its comments, so a later part of one is cut
// from the same text without asking for it again
var longTexts = struct {
	sync.Mutex
	texts map[string]cachedText
}{texts: map[string]cachedText{}}

type cachedText struct {
	text    string
	expires time.Time
}

// longText gives a part of a long text, reading the text with read unless it was read lately
func longText(ctx context.Context, key string, offset, partBytes int, read func() (string, error)) (string, error) {
	now := time.Now()
	longTexts.Lock()
	cached, found := longTexts.texts[key]
	longTexts.Unlock()
	text := cached.text
	if !found || now.After(cached.expires) {
		var err error
		if text, err = read(); err != nil {
			return "", err
		}
		longTexts.Lock()
		for k, t := range longTexts.texts {
			if now.After(t.expires) {
				delete(longTexts.texts, k)
			}
		}
		if len(longTexts.texts) >= maxLongTexts {
			// The one closest to expiring goes
			oldest := ""
			for k, t := range longTexts.texts {
				if oldest == "" || t.expires.Before(longTexts.texts[oldest].expires) {
					oldest = k
				}
			}
			delete(longTexts.texts, oldest)
		}
		longTexts.texts[key] = cachedText{text: text, expires: now.Add(longTextTTL)}
		longTexts.Unlock()
	} else {
		log.Debug().Ctx(ctx).Str("key", key).Msg("Using a long text read lately")
	}
	return webfetch.UntrustedLabel + "\n\n" + webfetch.Part(text, offset, partBytes), nil
}
