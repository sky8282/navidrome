package nativeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/deluan/rest"
	"github.com/navidrome/navidrome/model"
)

type feishinClientCtxKey struct{}

func feishinClientMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(strings.ToLower(r.UserAgent()), "feishin") {
			r = r.WithContext(context.WithValue(r.Context(), feishinClientCtxKey{}, true))
		}
		next.ServeHTTP(w, r)
	})
}

func isFeishinClient(ctx context.Context) bool {
	v, _ := ctx.Value(feishinClientCtxKey{}).(bool)
	return v
}

type songRepository struct {
	rest.Repository[model.MediaFile]
}

func newSongRepository(ds model.DataStore) rest.Repository[model.MediaFile] {
	return &songRepository{Repository: ds.MediaFile()}
}

func (r *songRepository) Read(ctx context.Context, id string) (*model.MediaFile, error) {
	mf, err := r.Repository.Read(ctx, id)
	if err != nil || mf == nil {
		return mf, err
	}
	if isFeishinClient(ctx) {
		mf.Lyrics = formatNativeLyricsForFeishin(mf.Lyrics)
	}
	return mf, nil
}

func (r *songRepository) ReadAll(ctx context.Context, options ...rest.QueryOptions) ([]model.MediaFile, error) {
	mfs, err := r.Repository.ReadAll(ctx, options...)
	if err != nil || !isFeishinClient(ctx) {
		return mfs, err
	}
	for i := range mfs {
		mfs[i].Lyrics = formatNativeLyricsForFeishin(mfs[i].Lyrics)
	}
	return mfs, nil
}

func formatNativeLyricsForFeishin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || !strings.HasPrefix(trimmed, "[") {
		return raw
	}
	var list model.LyricList
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil || len(list) == 0 {
		return raw
	}

	var mains []model.Lyrics
	for _, l := range list {
		if l.IsMainKind() {
			mains = append(mains, l)
		}
	}
	if len(mains) == 0 {
		mains = []model.Lyrics{list[0]}
	}

	tr := pickNativeTranslationTrack(list)
	hasCue := false
	for _, m := range mains {
		for _, l := range m.Line {
			if len(l.Cue) > 0 {
				hasCue = true
				break
			}
		}
		if hasCue {
			break
		}
	}
	if tr == nil && !hasCue {
		return raw
	}

	out := make(model.LyricList, len(mains))
	for i, lyrics := range mains {
		matcher := newNativeTranslationMatcher(lyrics.Line, tr)
		lines := make([]model.Line, 0, len(lyrics.Line)*2)
		for idx, line := range lyrics.Line {
			lines = append(lines, model.Line{
				Start: line.Start,
				End:   line.End,
				Value: formatNativeLineAsELRC(line),
			})
			if trLine, ok := matcher.next(idx, line); ok {
				trVal := formatNativeLineAsELRC(trLine)
				if trVal != "" {
					start := line.Start
					if start == nil {
						start = trLine.Start
					}
					lines = append(lines, model.Line{
						Start: start,
						End:   trLine.End,
						Value: trVal,
					})
				}
			}
		}
		lyrics.Line = lines
		lyrics.Agents = nil
		out[i] = lyrics
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return raw
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func pickNativeTranslationTrack(lyricsList model.LyricList) *model.Lyrics {
	var first *model.Lyrics
	for i := range lyricsList {
		if strings.EqualFold(strings.TrimSpace(lyricsList[i].Kind), model.LyricKindTranslation) {
			if first == nil {
				first = &lyricsList[i]
			}
			if strings.HasPrefix(strings.ToLower(lyricsList[i].Lang), "zh") {
				return &lyricsList[i]
			}
		}
	}
	return first
}

type nativeTranslationMatcher struct {
	byStart map[int64][]model.Line
	lines   []model.Line
	sameLen bool
}

func newNativeTranslationMatcher(mainLines []model.Line, tr *model.Lyrics) *nativeTranslationMatcher {
	if tr == nil || len(tr.Line) == 0 {
		return nil
	}
	byStart := make(map[int64][]model.Line, len(tr.Line))
	for _, l := range tr.Line {
		if l.Start != nil {
			byStart[*l.Start] = append(byStart[*l.Start], l)
		}
	}
	return &nativeTranslationMatcher{
		byStart: byStart,
		lines:   tr.Line,
		sameLen: len(tr.Line) == len(mainLines),
	}
}

func (m *nativeTranslationMatcher) next(index int, mainLine model.Line) (model.Line, bool) {
	if m == nil {
		return model.Line{}, false
	}
	if mainLine.Start != nil {
		if queue := m.byStart[*mainLine.Start]; len(queue) > 0 {
			m.byStart[*mainLine.Start] = queue[1:]
			return queue[0], true
		}
	}
	if m.sameLen && index < len(m.lines) && mainLine.Start == nil && m.lines[index].Start == nil {
		return m.lines[index], true
	}
	return model.Line{}, false
}

func formatNativeELRCTimestamp(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	minutes := ms / 60000
	seconds := (ms % 60000) / 1000
	millis := ms % 1000
	return fmt.Sprintf("<%02d:%02d.%03d>", minutes, seconds, millis)
}

func formatNativeLineAsELRC(line model.Line) string {
	if len(line.Cue) == 0 {
		return line.Value
	}
	var b strings.Builder
	cursor := 0
	var lastEnd *int64
	wroteCue := false
	for _, c := range line.Cue {
		if c.Start == nil {
			continue
		}
		if c.ByteStart >= cursor && c.ByteStart <= len(line.Value) {
			if c.ByteStart > cursor {
				if lastEnd != nil && *lastEnd < *c.Start {
					b.WriteString(formatNativeELRCTimestamp(*lastEnd))
				}
				b.WriteString(line.Value[cursor:c.ByteStart])
			} else if lastEnd != nil && *lastEnd < *c.Start {
				b.WriteString(formatNativeELRCTimestamp(*lastEnd))
			}
			b.WriteString(formatNativeELRCTimestamp(*c.Start))
			endByte := min(c.ByteEnd+1, len(line.Value))
			if endByte > c.ByteStart {
				b.WriteString(line.Value[c.ByteStart:endByte])
				cursor = endByte
			} else {
				b.WriteString(c.Value)
			}
		} else {
			if lastEnd != nil && *lastEnd < *c.Start {
				b.WriteString(formatNativeELRCTimestamp(*lastEnd))
			}
			b.WriteString(formatNativeELRCTimestamp(*c.Start))
			b.WriteString(c.Value)
		}
		lastEnd = c.End
		wroteCue = true
	}
	if !wroteCue {
		return line.Value
	}
	if cursor < len(line.Value) {
		b.WriteString(line.Value[cursor:])
	}
	if lastEnd != nil {
		b.WriteString(formatNativeELRCTimestamp(*lastEnd))
	} else if line.End != nil {
		b.WriteString(formatNativeELRCTimestamp(*line.End))
	}
	return b.String()
}
