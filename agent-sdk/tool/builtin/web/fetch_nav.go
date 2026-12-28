package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

const (
	fetchCursorPrefix      = "v1"
	fetchRevisionHexLen    = 16
	defaultMaxExcerptChars = 12000
	maxAllowedExcerptChars = 24000
	defaultMaxExcerptBytes = 24 * 1024
	defaultMaxFindMatches  = 10
	findContextBeforeRunes = 180
	findContextAfterRunes  = 240
	findContextSnapRunes   = 80
	maxMatchExcerptRunes   = 640
)

type fetchCursor struct {
	Offset   int
	Revision string
}

type documentSlice struct {
	Content    string
	Offset     int
	EndOffset  int
	TotalChars int
	HasMore    bool
}

type findMatch struct {
	MatchIndex    int
	Offset        int
	Line          int
	Section       string
	SectionAnchor string
	SectionURL    string
	Cursor        string
	Excerpt       string
}

type findResult struct {
	Matches      []findMatch
	TotalMatches int
	TotalChars   int
	Truncated    bool
	HasMore      bool
	NextOffset   int
	NextCursor   string
	CaseFoldHits int
}

func documentRevision(format string, fullPage bool, content string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(format))
	_, _ = h.Write([]byte{0})
	if fullPage {
		_, _ = h.Write([]byte("full"))
	} else {
		_, _ = h.Write([]byte("article"))
	}
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(content))
	return hex.EncodeToString(h.Sum(nil))[:fetchRevisionHexLen]
}

func formatFetchCursor(offset int, revision string) string {
	if offset < 0 {
		offset = 0
	}
	return fmt.Sprintf("%s:%d:%s", fetchCursorPrefix, offset, revision)
}

func parseFetchCursor(raw string) (fetchCursor, error) {
	trimmed := strings.TrimSpace(raw)
	parts := strings.Split(trimmed, ":")
	if len(parts) != 3 || parts[0] != fetchCursorPrefix {
		return fetchCursor{}, invalidCursorError()
	}
	offset, err := strconv.Atoi(parts[1])
	if err != nil || offset < 0 {
		return fetchCursor{}, invalidCursorError()
	}
	rev := parts[2]
	if len(rev) != fetchRevisionHexLen || !isLowerHex(rev) {
		return fetchCursor{}, invalidCursorError()
	}
	return fetchCursor{Offset: offset, Revision: rev}, nil
}

func invalidCursorError() error {
	err := tool.NewError(tool.ErrorCodeInvalidInput, "cursor is invalid")
	err.Hint = "Pass next_cursor or a match cursor returned by a previous WebFetch response, or omit cursor to start from the beginning."
	return err
}

func staleRevisionError(expected, current string) error {
	err := tool.NewError(
		tool.ErrorCodeStaleRevision,
		fmt.Sprintf("fetched document changed since cursor was issued (expected revision %s, current revision %s)", expected, current),
	)
	err.Hint = "Call WebFetch again without cursor to read the updated document, or use find to relocate the target symbol."
	return err
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func jsonEncodedRuneBytes(r rune) int {
	switch r {
	case '"', '\\', '\n', '\r', '\t', '\b', '\f':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		// Go's encoding/json escapes HTML-sensitive characters and JS line separators as \uXXXX.
		return 6
	default:
		if r < 0x20 {
			return 6
		}
		return utf8.RuneLen(r)
	}
}

func sliceDocument(content string, startRune int, maxChars int, maxJSONBytes int) documentSlice {
	if startRune < 0 {
		startRune = 0
	}
	if maxChars <= 0 {
		maxChars = defaultMaxExcerptChars
	}
	if maxJSONBytes <= 0 {
		maxJSONBytes = defaultMaxExcerptBytes
	}

	totalRunes := utf8.RuneCountInString(content)
	if startRune >= totalRunes {
		return documentSlice{
			Offset:     totalRunes,
			EndOffset:  totalRunes,
			TotalChars: totalRunes,
		}
	}

	startByte := runeOffsetToByteIndex(content, startRune)
	hardEndByte := startByte
	hardEndRune := startRune
	usedJSONBytes := 0
	for hardEndByte < len(content) && hardEndRune-startRune < maxChars {
		r, width := utf8.DecodeRuneInString(content[hardEndByte:])
		cost := jsonEncodedRuneBytes(r)
		if hardEndRune > startRune && usedJSONBytes+cost > maxJSONBytes {
			break
		}
		usedJSONBytes += cost
		hardEndByte += width
		hardEndRune++
	}

	endByte := hardEndByte
	endRune := hardEndRune
	if endRune < totalRunes {
		// Softly snap back to a nearby newline boundary to avoid splitting lines mid-token
		// while preserving exact consecutive slice concatenation (no gaps or overlap).
		snapWindow := min(400, (endRune-startRune)/10)
		if snapWindow > 0 {
			candByte, candRune, ok := lastNewlineWithinRunes(content, startByte, endByte, endRune, snapWindow)
			if ok && candRune > startRune {
				endByte = candByte
				endRune = candRune
			}
		}
		// Never split a CRLF pair across consecutive slices.
		if endByte > startByte && endByte < len(content) && content[endByte-1] == '\r' && content[endByte] == '\n' && endRune-1 > startRune {
			endByte--
			endRune--
		}
	}

	return documentSlice{
		Content:    content[startByte:endByte],
		Offset:     startRune,
		EndOffset:  endRune,
		TotalChars: totalRunes,
		HasMore:    endRune < totalRunes,
	}
}

func lastNewlineWithinRunes(content string, startByte, endByte, endRune, maxBackRunes int) (int, int, bool) {
	pos := endByte
	curRune := endRune
	back := 0
	for pos > startByte && back < maxBackRunes {
		r, width := utf8.DecodeLastRuneInString(content[startByte:pos])
		if r == '\n' {
			return pos, curRune, true
		}
		pos -= width
		curRune--
		back++
	}
	return 0, 0, false
}

func runeOffsetToByteIndex(s string, targetRune int) int {
	if targetRune <= 0 {
		return 0
	}
	count := 0
	for byteIdx := range s {
		if count == targetRune {
			return byteIdx
		}
		count++
	}
	return len(s)
}

func findInDocument(
	ctx context.Context,
	doc renderedDocument,
	finalURL string,
	revision string,
	needle string,
	startRune int,
	maxMatches int,
	maxChars int,
	maxJSONBytes int,
) (findResult, error) {
	content := doc.Content
	totalRunes := utf8.RuneCountInString(content)
	if maxMatches <= 0 {
		maxMatches = defaultMaxFindMatches
	}
	if maxChars <= 0 {
		maxChars = defaultMaxExcerptChars
	}
	if maxJSONBytes <= 0 {
		maxJSONBytes = defaultMaxExcerptBytes
	}

	res := findResult{TotalChars: totalRunes}
	if needle == "" || content == "" {
		return res, nil
	}

	// Single-pass forward scanner tracking exact rune offset and 1-based line number.
	curByte := 0
	curRune := 0
	curLine := 1
	advanceTo := func(targetByte int) {
		for curByte < targetByte {
			r, width := utf8.DecodeRuneInString(content[curByte:])
			if r == '\n' {
				curLine++
			}
			curByte += width
			curRune++
		}
	}

	searchPos := 0
	usedChars := 0
	usedJSONBytes := 0
	budgetExhausted := false

	for searchPos <= len(content)-len(needle) {
		if err := ctx.Err(); err != nil {
			return findResult{}, err
		}
		rel := strings.Index(content[searchPos:], needle)
		if rel < 0 {
			break
		}
		matchByte := searchPos + rel
		advanceTo(matchByte)
		res.TotalMatches++

		matchRune := curRune
		matchLine := curLine
		nextSearchPos := matchByte + len(needle)

		if matchRune >= startRune {
			if budgetExhausted {
				if !res.HasMore {
					res.HasMore = true
					res.Truncated = true
					res.NextOffset = matchRune
					res.NextCursor = formatFetchCursor(matchRune, revision)
				}
			} else if len(res.Matches) >= maxMatches {
				budgetExhausted = true
				res.HasMore = true
				res.Truncated = true
				res.NextOffset = matchRune
				res.NextCursor = formatFetchCursor(matchRune, revision)
			} else {
				excerptBudgetRunes := min(maxMatchExcerptRunes, maxChars)
				excerpt, readOffset := buildMatchExcerpt(content, matchByte, matchByte+len(needle), matchRune, excerptBudgetRunes)
				excerptRunes := utf8.RuneCountInString(excerpt)
				excerptJSONBytes := jsonEncodedStringBytes(excerpt) + 160 // reserve metadata overhead per match
				if len(res.Matches) > 0 && (usedChars+excerptRunes > maxChars || usedJSONBytes+excerptJSONBytes > maxJSONBytes) {
					budgetExhausted = true
					res.HasMore = true
					res.Truncated = true
					res.NextOffset = matchRune
					res.NextCursor = formatFetchCursor(matchRune, revision)
				} else {
					if usedJSONBytes+excerptJSONBytes > maxJSONBytes {
						excerpt = trimExcerptToJSONBudget(excerpt, needle, max(maxJSONBytes-usedJSONBytes-160, 128))
						excerptRunes = utf8.RuneCountInString(excerpt)
						excerptJSONBytes = jsonEncodedStringBytes(excerpt) + 160
					}
					item := findMatch{
						MatchIndex: res.TotalMatches,
						Offset:     matchRune,
						Line:       matchLine,
						Cursor:     formatFetchCursor(readOffset, revision),
						Excerpt:    excerpt,
					}
					if sec, ok := sectionForOffset(doc.Sections, matchRune); ok {
						item.Section = sec.Title
						item.SectionAnchor = sec.Anchor
						if sec.Anchor != "" {
							item.SectionURL = withURLFragment(finalURL, sec.Anchor)
						}
					}
					res.Matches = append(res.Matches, item)
					usedChars += excerptRunes
					usedJSONBytes += excerptJSONBytes
				}
			}
		}

		searchPos = nextSearchPos
	}

	if res.TotalMatches == 0 {
		res.CaseFoldHits = countCaseInsensitiveMatches(content, needle, 20)
	}
	return res, nil
}

// buildMatchExcerpt extracts a bounded window around [matchStart, matchEnd)
// aligned to nearby line boundaries and returns the excerpt plus a clean
// continuation rune offset (near the start of the match line) for full reads.
func buildMatchExcerpt(content string, matchStart, matchEnd, matchRune, maxExcerptRunes int) (string, int) {
	needleRunes := utf8.RuneCountInString(content[matchStart:matchEnd])
	if maxExcerptRunes <= 0 {
		maxExcerptRunes = maxMatchExcerptRunes
	}

	beforeBudget := findContextBeforeRunes
	afterBudget := findContextAfterRunes
	if avail := maxExcerptRunes - needleRunes; avail < beforeBudget+afterBudget {
		if avail <= 0 {
			beforeBudget = 0
			afterBudget = 0
		} else {
			beforeBudget = avail / 2
			afterBudget = avail - beforeBudget
		}
	}

	winStartByte, winStartRune := stepBackRunes(content, matchStart, matchRune, beforeBudget)
	if winStartByte > 0 && beforeBudget > 0 {
		if snappedByte, snappedRune, ok := snapStartToLineBoundary(content, winStartByte, winStartRune, findContextSnapRunes); ok {
			winStartByte = snappedByte
			winStartRune = snappedRune
		}
	}

	matchEndRune := matchRune + needleRunes
	winEndByte, _ := stepForwardRunes(content, matchEnd, matchEndRune, afterBudget)
	if winEndByte < len(content) && afterBudget > 0 {
		if snappedByte, _, ok := snapEndToLineBoundary(content, winEndByte, matchEndRune+afterBudget, findContextSnapRunes); ok {
			winEndByte = snappedByte
		}
	}

	// If needle itself exceeded maxExcerptRunes, slice safely on rune boundaries.
	excerpt := content[winStartByte:winEndByte]
	trimmedStart := winStartByte > 0
	trimmedEnd := winEndByte < len(content)
	if utf8.RuneCountInString(excerpt) > maxExcerptRunes && maxExcerptRunes >= 4 {
		cutByte := runeOffsetToByteIndex(excerpt, maxExcerptRunes-1)
		excerpt = excerpt[:cutByte]
		trimmedEnd = true
	}

	var b strings.Builder
	if trimmedStart {
		b.WriteString("…")
	}
	b.WriteString(excerpt)
	if trimmedEnd {
		b.WriteString("…")
	}

	// Compute a clean line-aligned start offset slightly before the match so calling
	// WebFetch with cursor=match.cursor reads the full surrounding declaration/example,
	// falling back to winStartRune on very long single lines (e.g. minified JSON).
	readOffset := lineStartOffsetBefore(content, matchStart, matchRune, 2, findContextBeforeRunes+findContextSnapRunes)
	if readOffset < 0 {
		readOffset = winStartRune
	}
	return b.String(), readOffset
}

func lineStartOffsetBefore(content string, bytePos int, runePos int, extraLines int, maxBackRunes int) int {
	pos := bytePos
	curRune := runePos
	newlinesFound := 0
	back := 0
	for pos > 0 && back < maxBackRunes {
		r, width := utf8.DecodeLastRuneInString(content[:pos])
		if r == '\n' {
			if newlinesFound == extraLines {
				return curRune
			}
			newlinesFound++
		}
		pos -= width
		curRune--
		back++
	}
	if pos == 0 {
		return 0
	}
	return -1
}

func stepBackRunes(s string, bytePos int, runePos int, count int) (int, int) {
	for bytePos > 0 && count > 0 {
		_, width := utf8.DecodeLastRuneInString(s[:bytePos])
		bytePos -= width
		runePos--
		count--
	}
	return bytePos, runePos
}

func stepForwardRunes(s string, bytePos int, runePos int, count int) (int, int) {
	for bytePos < len(s) && count > 0 {
		_, width := utf8.DecodeRuneInString(s[bytePos:])
		bytePos += width
		runePos++
		count--
	}
	return bytePos, runePos
}

func snapStartToLineBoundary(s string, bytePos int, runePos int, maxSnap int) (int, int, bool) {
	pos := bytePos
	curRune := runePos
	for steps := 0; pos > 0 && steps < maxSnap; steps++ {
		r, width := utf8.DecodeLastRuneInString(s[:pos])
		if r == '\n' {
			return pos, curRune, true
		}
		pos -= width
		curRune--
	}
	if pos == 0 {
		return 0, 0, true
	}
	return 0, 0, false
}

func snapEndToLineBoundary(s string, bytePos int, runePos int, maxSnap int) (int, int, bool) {
	pos := bytePos
	curRune := runePos
	for steps := 0; pos < len(s) && steps < maxSnap; steps++ {
		r, width := utf8.DecodeRuneInString(s[pos:])
		if r == '\n' {
			return pos, curRune, true
		}
		pos += width
		curRune++
	}
	if pos == len(s) {
		return len(s), curRune, true
	}
	return 0, 0, false
}

func jsonEncodedStringBytes(s string) int {
	total := 2 // quotes
	for _, r := range s {
		total += jsonEncodedRuneBytes(r)
	}
	return total
}

func trimExcerptToJSONBudget(excerpt string, needle string, maxJSONBytes int) string {
	if jsonEncodedStringBytes(excerpt) <= maxJSONBytes {
		return excerpt
	}
	// Try to keep the needle visible even under very tight budgets.
	if idx := strings.Index(excerpt, needle); idx >= 0 {
		start := idx
		end := idx + len(needle)
		budget := maxJSONBytes - 8
		used := jsonEncodedStringBytes(excerpt[start:end])
		if used > budget {
			var b strings.Builder
			for _, r := range excerpt[start:end] {
				cost := jsonEncodedRuneBytes(r)
				if b.Len() > 0 && jsonEncodedStringBytes(b.String())+cost > budget {
					break
				}
				b.WriteRune(r)
			}
			return b.String() + "…"
		}
		for used < budget && (start > 0 || end < len(excerpt)) {
			progressed := false
			if start > 0 {
				r, w := utf8.DecodeLastRuneInString(excerpt[:start])
				cost := jsonEncodedRuneBytes(r)
				if used+cost <= budget {
					start -= w
					used += cost
					progressed = true
				}
			}
			if end < len(excerpt) {
				r, w := utf8.DecodeRuneInString(excerpt[end:])
				cost := jsonEncodedRuneBytes(r)
				if used+cost <= budget {
					end += w
					used += cost
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
		out := excerpt[start:end]
		if start > 0 && !strings.HasPrefix(out, "…") {
			out = "…" + out
		}
		if end < len(excerpt) && !strings.HasSuffix(out, "…") {
			out += "…"
		}
		return out
	}
	var b strings.Builder
	used := 4
	for _, r := range excerpt {
		cost := jsonEncodedRuneBytes(r)
		if b.Len() > 0 && used+cost > maxJSONBytes {
			break
		}
		used += cost
		b.WriteRune(r)
	}
	return b.String() + "…"
}

func sectionForOffset(sections []sectionHeading, runeOffset int) (sectionHeading, bool) {
	if len(sections) == 0 {
		return sectionHeading{}, false
	}
	idx := sort.Search(len(sections), func(i int) bool {
		return sections[i].Offset > runeOffset
	})
	if idx == 0 {
		return sectionHeading{}, false
	}
	return sections[idx-1], true
}

func withURLFragment(rawURL string, anchor string) string {
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL + "#" + anchor
	}
	u.Fragment = anchor
	return u.String()
}

func countCaseInsensitiveMatches(content string, needle string, limit int) int {
	lowerNeedle := strings.ToLower(needle)
	if lowerNeedle == "" {
		return 0
	}
	lowerContent := strings.ToLower(content)
	count := 0
	pos := 0
	for pos <= len(lowerContent)-len(lowerNeedle) && count < limit {
		idx := strings.Index(lowerContent[pos:], lowerNeedle)
		if idx < 0 {
			break
		}
		count++
		pos += idx + len(lowerNeedle)
	}
	return count
}
