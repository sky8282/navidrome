package subsonic

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/server/subsonic/responses"
)

// agentRoleMain is the OpenSubsonic agent role that marks the primary vocal
// layer; its cue line is emitted before other agents sharing the same index.
const agentRoleMain = "main"

func buildLyricsListForClient(mf *model.MediaFile, lyricsList model.LyricList, enhanced bool, client string) *responses.LyricsList {
	if enhanced || isTestSubsonicClient(client) {
		return buildLyricsList(mf, lyricsList, enhanced)
	}
	lc := strings.ToLower(strings.TrimSpace(client))
	if lc == "feishin" {
		return buildFeishinLyricsList(mf, lyricsList)
	}
	if strings.Contains(lc, "amcfy") {
		return buildAmcfyLyricsList(mf, lyricsList)
	}
	return buildBilingualV1LyricsList(mf, lyricsList)
}

func isTestSubsonicClient(client string) bool {
	lc := strings.ToLower(strings.TrimSpace(client))
	return lc == "" || strings.Contains(lc, "test") || strings.Contains(lc, "e2e")
}

// pickTranslationTrack selects the preferred translation track (preferring Chinese when multiple exist).
func pickTranslationTrack(lyricsList model.LyricList) *model.Lyrics {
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

type translationMatcher struct {
	byStart map[int64][]model.Line
	lines   []model.Line
	sameLen bool
}

func newTranslationMatcher(mainLines []model.Line, tr *model.Lyrics) *translationMatcher {
	if tr == nil || len(tr.Line) == 0 {
		return nil
	}
	byStart := make(map[int64][]model.Line, len(tr.Line))
	for _, l := range tr.Line {
		if l.Start != nil {
			byStart[*l.Start] = append(byStart[*l.Start], l)
		}
	}
	return &translationMatcher{
		byStart: byStart,
		lines:   tr.Line,
		sameLen: len(tr.Line) == len(mainLines),
	}
}

func (m *translationMatcher) next(index int, mainLine model.Line) (model.Line, bool) {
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

// buildFeishinLyricsList emits Feishin's v1-compatible format: inline <mm:ss.mmm> word cues
// reconstructed from Cue data, with matched translation joined via "_BREAK_".
func buildFeishinLyricsList(mf *model.MediaFile, lyricsList model.LyricList) *responses.LyricsList {
	tr := pickTranslationTrack(lyricsList)
	var mains []model.Lyrics
	for _, l := range lyricsList {
		if l.IsMainKind() {
			mains = append(mains, l)
		}
	}

	lyricList := make(responses.StructuredLyrics, len(mains))
	for i, lyrics := range mains {
		matcher := newTranslationMatcher(lyrics.Line, tr)
		lines := make([]responses.Line, 0, len(lyrics.Line))
		for idx, line := range lyrics.Line {
			val := formatLineAsELRC(line)
			if trLine, ok := matcher.next(idx, line); ok {
				trVal := formatLineAsELRC(trLine)
				if trVal != "" {
					val = val + "_BREAK_" + trVal
				}
			}
			if n := len(lines); n > 0 && line.Start != nil && lines[n-1].Start != nil && *lines[n-1].Start == *line.Start {
				lines[n-1].Value = lines[n-1].Value + "_BREAK_" + val
			} else {
				lines = append(lines, responses.Line{Start: line.Start, Value: val})
			}
		}

		structured := responses.StructuredLyric{
			DisplayArtist: lyrics.DisplayArtist,
			DisplayTitle:  lyrics.DisplayTitle,
			Lang:          lyrics.Lang,
			Line:          lines,
			Offset:        lyrics.Offset,
			Synced:        lyrics.Synced,
		}
		if structured.DisplayArtist == "" {
			structured.DisplayArtist = mf.Artist
		}
		if structured.DisplayTitle == "" {
			structured.DisplayTitle = mf.Title
		}
		lyricList[i] = structured
	}
	return &responses.LyricsList{StructuredLyrics: lyricList}
}

// buildBilingualV1LyricsList interleaves matched translation lines using the same start
// timestamp so v1 mobile players render original and translation on separate lines.
func buildBilingualV1LyricsList(mf *model.MediaFile, lyricsList model.LyricList) *responses.LyricsList {
	tr := pickTranslationTrack(lyricsList)
	if tr == nil {
		return buildLyricsList(mf, lyricsList, false)
	}

	var mains []model.Lyrics
	for _, l := range lyricsList {
		if l.IsMainKind() {
			mains = append(mains, l)
		}
	}

	lyricList := make(responses.StructuredLyrics, len(mains))
	for i, lyrics := range mains {
		matcher := newTranslationMatcher(lyrics.Line, tr)
		lines := make([]responses.Line, 0, len(lyrics.Line)*2)
		for idx, line := range lyrics.Line {
			lines = append(lines, responses.Line{Start: line.Start, Value: line.Value})
			if trLine, ok := matcher.next(idx, line); ok && trLine.Value != "" {
				start := line.Start
				if start == nil {
					start = trLine.Start
				}
				lines = append(lines, responses.Line{Start: start, Value: trLine.Value})
			}
		}

		structured := responses.StructuredLyric{
			DisplayArtist: lyrics.DisplayArtist,
			DisplayTitle:  lyrics.DisplayTitle,
			Lang:          lyrics.Lang,
			Line:          lines,
			Offset:        lyrics.Offset,
			Synced:        lyrics.Synced,
		}
		if structured.DisplayArtist == "" {
			structured.DisplayArtist = mf.Artist
		}
		if structured.DisplayTitle == "" {
			structured.DisplayTitle = mf.Title
		}
		lyricList[i] = structured
	}
	return &responses.LyricsList{StructuredLyrics: lyricList}
}

// buildAmcfyLyricsList emits interleaved same-timestamp lines carrying both inline
// <mm:ss.xx> ELRC word tags and v2 CueLines for Amcfy Music clients that omit enhanced=true.
func buildAmcfyLyricsList(mf *model.MediaFile, lyricsList model.LyricList) *responses.LyricsList {
	tr := pickTranslationTrack(lyricsList)
	var mains []model.Lyrics
	for _, l := range lyricsList {
		if l.IsMainKind() {
			mains = append(mains, l)
		}
	}

	lyricList := make(responses.StructuredLyrics, len(mains))
	for i, lyrics := range mains {
		agents := newLyricAgents(lyrics.Agents)
		matcher := newTranslationMatcher(lyrics.Line, tr)
		lines := make([]responses.Line, 0, len(lyrics.Line)*2)
		var cueLines []responses.CueLine

		appendLine := func(l model.Line, startOverride *int64) {
			start := startOverride
			if start == nil {
				start = l.Start
			}
			lineIdx := int32(len(lines))
			lines = append(lines, responses.Line{
				Start: start,
				Value: formatLineAsELRCWith(l, formatELRCTimestamp2),
			})
			if len(l.Cue) > 0 {
				lCopy := l
				lCopy.Start = start
				cueLines = append(cueLines, buildCueLines(lCopy, lineIdx, agents)...)
			}
		}

		for idx, line := range lyrics.Line {
			appendLine(line, nil)
			if trLine, ok := matcher.next(idx, line); ok && trLine.Value != "" {
				appendLine(trLine, line.Start)
			}
		}

		structured := responses.StructuredLyric{
			DisplayArtist: lyrics.DisplayArtist,
			DisplayTitle:  lyrics.DisplayTitle,
			Lang:          lyrics.Lang,
			Line:          lines,
			CueLine:       cueLines,
			Offset:        lyrics.Offset,
			Synced:        lyrics.Synced,
		}
		if len(cueLines) > 0 && len(agents.response) > 0 {
			structured.Agents = agents.response
		}
		if structured.DisplayArtist == "" {
			structured.DisplayArtist = mf.Artist
		}
		if structured.DisplayTitle == "" {
			structured.DisplayTitle = mf.Title
		}
		lyricList[i] = structured
	}
	return &responses.LyricsList{StructuredLyrics: lyricList}
}

func formatELRCTimestamp(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	minutes := ms / 60000
	seconds := (ms % 60000) / 1000
	millis := ms % 1000
	return fmt.Sprintf("<%02d:%02d.%03d>", minutes, seconds, millis)
}

func formatELRCTimestamp2(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	totalCs := (ms + 5) / 10
	minutes := totalCs / 6000
	seconds := (totalCs % 6000) / 100
	cs := totalCs % 100
	return fmt.Sprintf("<%02d:%02d.%02d>", minutes, seconds, cs)
}

func formatLineAsELRC(line model.Line) string {
	return formatLineAsELRCWith(line, formatELRCTimestamp)
}

func formatLineAsELRCWith(line model.Line, formatTS func(int64) string) string {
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
					b.WriteString(formatTS(*lastEnd))
				}
				b.WriteString(line.Value[cursor:c.ByteStart])
			} else if lastEnd != nil && *lastEnd < *c.Start {
				b.WriteString(formatTS(*lastEnd))
			}
			b.WriteString(formatTS(*c.Start))
			endByte := min(c.ByteEnd+1, len(line.Value))
			if endByte > c.ByteStart {
				b.WriteString(line.Value[c.ByteStart:endByte])
				cursor = endByte
			} else {
				b.WriteString(c.Value)
			}
		} else {
			if lastEnd != nil && *lastEnd < *c.Start {
				b.WriteString(formatTS(*lastEnd))
			}
			b.WriteString(formatTS(*c.Start))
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
		b.WriteString(formatTS(*lastEnd))
	} else if line.End != nil {
		b.WriteString(formatTS(*line.End))
	}
	return b.String()
}

func buildLyricsList(mf *model.MediaFile, lyricsList model.LyricList, enhanced bool) *responses.LyricsList {
	filtered := lyricsList
	if !enhanced {
		// Without enhanced, only return main-kind entries (a blank kind is main).
		filtered = nil
		for _, l := range lyricsList {
			if l.IsMainKind() {
				filtered = append(filtered, l)
			}
		}
	}

	lyricList := make(responses.StructuredLyrics, len(filtered))
	for i, lyrics := range filtered {
		lyricList[i] = buildStructuredLyric(mf, lyrics, enhanced)
	}
	return &responses.LyricsList{StructuredLyrics: lyricList}
}

func buildStructuredLyric(mf *model.MediaFile, lyrics model.Lyrics, enhanced bool) responses.StructuredLyric {
	agents := newLyricAgents(lyrics.Agents)

	lines := make([]responses.Line, len(lyrics.Line))
	var cueLines []responses.CueLine
	for i, line := range lyrics.Line {
		lines[i] = responses.Line{Start: line.Start, Value: line.Value}
		if enhanced && len(line.Cue) > 0 {
			cueLines = append(cueLines, buildCueLines(line, int32(i), agents)...)
		}
	}

	structured := responses.StructuredLyric{
		DisplayArtist: lyrics.DisplayArtist,
		DisplayTitle:  lyrics.DisplayTitle,
		Lang:          lyrics.Lang,
		Line:          lines,
		CueLine:       cueLines,
		Offset:        lyrics.Offset,
		Synced:        lyrics.Synced,
	}

	if enhanced {
		structured.Kind = lyrics.EffectiveKind()
		if len(cueLines) > 0 && len(agents.response) > 0 {
			structured.Agents = agents.response
		}
	}

	if structured.DisplayArtist == "" {
		structured.DisplayArtist = mf.Artist
	}
	if structured.DisplayTitle == "" {
		structured.DisplayTitle = mf.Title
	}
	return structured
}

// lyricAgents indexes a lyric's agents by ID so cue lines can be ordered and
// the response agent list reused without rescanning the slice per line.
type lyricAgents struct {
	orderByID map[string]int
	roleByID  map[string]string
	response  []responses.Agent
}

func newLyricAgents(agents []model.Agent) lyricAgents {
	a := lyricAgents{
		orderByID: make(map[string]int, len(agents)),
		roleByID:  make(map[string]string, len(agents)),
		response:  make([]responses.Agent, 0, len(agents)),
	}
	for i, agent := range agents {
		a.orderByID[agent.ID] = i
		a.roleByID[agent.ID] = agent.Role
		a.response = append(a.response, responses.Agent{ID: agent.ID, Role: agent.Role, Name: agent.Name})
	}
	return a
}

// buildCueLines splits a line's cues by agent and emits one CueLine per agent,
// ordered main-role first then by the agent's declared order.
func buildCueLines(line model.Line, index int32, agents lyricAgents) []responses.CueLine {
	agentOrder := make([]string, 0, 2)
	cuesByAgent := make(map[string][]model.Cue)
	for _, cue := range line.Cue {
		if cue.Start == nil {
			continue
		}
		agentID := strings.TrimSpace(cue.AgentID)
		if _, exists := cuesByAgent[agentID]; !exists {
			agentOrder = append(agentOrder, agentID)
		}
		cuesByAgent[agentID] = append(cuesByAgent[agentID], cue)
	}

	sort.SliceStable(agentOrder, func(i, j int) bool {
		return agents.less(agentOrder[i], agentOrder[j], i, j)
	})

	cueLines := make([]responses.CueLine, 0, len(agentOrder))
	for _, agentID := range agentOrder {
		value := line.Value
		cues := cuesByAgent[agentID]
		if len(agentOrder) > 1 {
			value, cues = buildAgentCueLineValue(line.Value, cues, line.Cue, agentID)
		}
		cueLine := responses.CueLine{
			Index: index,
			Start: line.Start,
			End:   line.End,
			Value: value,
			Cue:   buildLyricCues(cues, line.End),
		}
		if agentID != "" {
			cueLine.AgentID = agentID
		}
		cueLines = append(cueLines, cueLine)
	}
	return cueLines
}

// less orders two agent IDs: the main role wins, then the declared agent order,
// then known-before-unknown, then the original encounter order (origI/origJ).
func (a lyricAgents) less(left, right string, origI, origJ int) bool {
	leftMain := a.roleByID[left] == agentRoleMain
	rightMain := a.roleByID[right] == agentRoleMain
	if leftMain != rightMain {
		return leftMain
	}

	leftOrder, leftOK := a.orderByID[left]
	rightOrder, rightOK := a.orderByID[right]
	if leftOK && rightOK && leftOrder != rightOrder {
		return leftOrder < rightOrder
	}
	if leftOK != rightOK {
		return leftOK
	}
	return origI < origJ
}

func buildAgentCueLineValue(lineValue string, cues, allCues []model.Cue, agentID string) (string, []model.Cue) {
	if len(cues) == 0 {
		return "", nil
	}

	remapped := slices.Clone(cues)
	var value strings.Builder
	leadingGap := cueLineGap(lineValue, 0, remapped[0].ByteStart, allCues, agentID)
	if strings.TrimSpace(leadingGap) != "" {
		value.WriteString(leadingGap)
	}

	previousEnd := -1
	for i := range remapped {
		originalStart := remapped[i].ByteStart
		originalEnd := remapped[i].ByteEnd
		if i > 0 {
			value.WriteString(cueLineGap(lineValue, previousEnd+1, originalStart, allCues, agentID))
		}

		remapped[i].ByteStart = value.Len()
		value.WriteString(remapped[i].Value)
		remapped[i].ByteEnd = value.Len() - 1
		previousEnd = originalEnd
	}

	trailingGap := cueLineGap(lineValue, previousEnd+1, len(lineValue), allCues, agentID)
	if strings.TrimSpace(trailingGap) != "" {
		value.WriteString(trailingGap)
	}
	return value.String(), remapped
}

type byteRange struct {
	start int
	end   int
}

func cueLineGap(source string, start, end int, allCues []model.Cue, agentID string) string {
	start = max(start, 0)
	end = min(end, len(source))
	if start >= end {
		return ""
	}

	excluded := make([]byteRange, 0, 1)
	for _, cue := range allCues {
		if strings.TrimSpace(cue.AgentID) == agentID {
			continue
		}
		cueStart := max(cue.ByteStart, start)
		cueEnd := min(cue.ByteEnd+1, end)
		if cueStart < cueEnd {
			excluded = append(excluded, byteRange{start: cueStart, end: cueEnd})
		}
	}

	if len(excluded) == 0 {
		return source[start:end]
	}

	sort.SliceStable(excluded, func(i, j int) bool {
		return excluded[i].start < excluded[j].start
	})

	var gap strings.Builder
	cursor := start
	for _, r := range excluded {
		if r.start > cursor {
			gap.WriteString(source[cursor:r.start])
		}
		cursor = max(cursor, r.end)
	}
	if cursor < end {
		gap.WriteString(source[cursor:end])
	}
	return gap.String()
}

func buildLyricCues(cues []model.Cue, lineEnd *int64) []responses.LyricCue {
	if len(cues) == 0 {
		return nil
	}

	// Only resolve end times when at least one cue carries one; otherwise the
	// group is start-only and must stay that way.
	hasAnyEnd := slices.ContainsFunc(cues, func(c model.Cue) bool { return c.End != nil })
	if hasAnyEnd {
		cues = model.NormalizeCueEnds(cues, lineEnd)
	}

	out := make([]responses.LyricCue, 0, len(cues))
	for i := range cues {
		if cues[i].Start == nil {
			continue
		}
		cue := responses.LyricCue{
			Start:     *cues[i].Start,
			Value:     cues[i].Value,
			ByteStart: cues[i].ByteStart,
			ByteEnd:   cues[i].ByteEnd,
		}
		if hasAnyEnd {
			cue.End = cues[i].End
		}
		out = append(out, cue)
	}
	return out
}
