package tool

import (
	"strconv"
	"strings"

	"github.com/aymanbagabas/go-udiff"
)

const (
	maxEditWindowBytes = 128 << 10
	maxEditDiffBytes   = 16 << 10
)

func replacementDiff(path, before string, start, end int, replacement string) (string, error) {
	if before[start:end] == replacement {
		return "", nil
	}

	// Compare only the affected lines and their surrounding context.
	const context = udiff.DefaultContextLines
	left, right := start, end
	for range context + 1 {
		left = strings.LastIndexByte(before[:left], '\n')
		if left < 0 {
			break
		}
	}
	left++
	for range context + 1 {
		n := strings.IndexByte(before[right:], '\n')
		if n < 0 {
			right = len(before)
			break
		}
		right += n + 1
	}
	if right-left > maxEditWindowBytes || start-left+len(replacement)+right-end > maxEditWindowBytes {
		return "[diff omitted: change is too large to display]", nil
	}

	oldWindow := strings.ToValidUTF8(before[left:right], "\uFFFD")
	newWindow := strings.ToValidUTF8(before[left:start]+replacement+before[end:right], "\uFFFD")
	if strings.ContainsAny(path, "\r\n\t") {
		path = strconv.Quote(path)
	}
	diff, err := udiff.ToUnifiedDiff(path, path, oldWindow, udiff.Strings(oldWindow, newWindow), context)
	if err != nil {
		return "", err
	}
	firstLine := strings.Count(before[:left], "\n")
	for _, hunk := range diff.Hunks {
		hunk.FromLine += firstLine
		hunk.ToLine += firstLine
	}
	text := diff.String()
	if len(text) > maxEditDiffBytes {
		const marker = "\n[diff truncated]"
		text = utf8Prefix(text, maxEditDiffBytes-len(marker)) + marker
	}
	return text, nil
}
