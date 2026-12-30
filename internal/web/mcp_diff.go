package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"plainmote/internal/linediff"
	"plainmote/internal/store"
)

func (a *App) mcpDiffVersions(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource string `json:"resource"`
		From     *int   `json:"from"`
		To       *int   `json:"to"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	ref, start, end := in.Resource, in.From, in.To
	if !mcpValidVersion(start) || !mcpValidVersion(end) {
		return mcpProblem("invalid_arguments: from and to must be versions from 1 to 2147483647.")
	}
	resource, problem, err := a.mcpResolve(x, ref)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if mcpEncrypted(resource) {
		return mcpProblem("%s", mcpEncryptedText)
	}
	to, from := resource.Version, 0
	if end != nil {
		to = *end
	}
	if start != nil {
		from = *start
	} else {
		earlier, err := a.db.VersionsBefore(x.r.Context(), x.user.ID, resource.ID, min(resource.Version, to), 1)
		if err != nil {
			return mcpOutcome{}, err
		}
		for _, v := range earlier {
			if v.Number < to {
				from = v.Number
				break
			}
		}
		if from == 0 {
			return mcpProblem("not_found: %s has no version before %d to compare it with; list_versions shows retained snapshots.", mcpLabel(resource), to)
		}
	}
	if from == to {
		return mcpProblem("invalid_arguments: from and to are both version %d.", to)
	}
	before, problem, err := a.mcpVersionText(x, resource, from)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	after, problem, err := a.mcpVersionText(x, resource, to)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	diff := linediff.ComparePreview(before, after)
	structured := map[string]any{
		"id": resource.ID, "from": from, "to": to, "added": diff.Added, "removed": diff.Removed,
		"url": a.baseURL(x.r) + "/resources/" + resource.ID,
	}
	header := fmt.Sprintf("%s · version %d → %d", mcpLabel(resource), from, to)
	if diff.TooLarge {
		structured["too_large"] = true
		structured["added"], structured["removed"] = -1, -1
		return mcpOutcome{structured: structured, text: []string{header + " · comparison limit reached. Line counts are unknown (-1). Read each version with read_resource."}}, nil
	}
	unified, truncated := unifiedDiff(diff, from, to)
	structured["diff"] = unified
	header += fmt.Sprintf(" · %d lines added, %d removed", diff.Added, diff.Removed)
	if before != after && diff.Added == 0 && diff.Removed == 0 {
		structured["format_only"] = true
		header += " · only line endings or the final newline changed"
	}
	if truncated {
		structured["truncated"] = true
		header += " · truncated preview only. Use read_resource with each version for full text."
	}
	return mcpOutcome{structured: structured, text: []string{header, unified}}, nil
}

// mcpVersionText is the whole text of a resource, now or at an earlier
// version. The problem says why there is none: no such version, or content
// that is encrypted or not text.
func (a *App) mcpVersionText(x mcpExchange, resource Resource, number int) (string, string, error) {
	ctx := x.r.Context()
	contentType, encoding := resource.ContentType, resource.ContentEncoding
	read := func() ([]byte, error) { return a.db.ReadContent(ctx, resource) }
	if number != resource.Version {
		earlier, err := a.db.VersionForOwner(ctx, x.user.ID, resource.ID, number)
		if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Sprintf("not_found: %s has no version %d; list_versions shows retained snapshots.", mcpLabel(resource), number), nil
		}
		if err != nil {
			return "", "", err
		}
		if len(earlier.SealedMeta) > 0 || earlier.ContentType == store.SealedContentType || earlier.ContentType == store.EncryptedContentType {
			return "", mcpEncryptedText, nil
		}
		contentType, encoding = earlier.ContentType, earlier.ContentEncoding
		read = func() ([]byte, error) { return a.db.ReadVersion(ctx, earlier) }
	}
	notText := fmt.Sprintf("read_only_resource: Version %d of %s is %s content, not text.", number, mcpLabel(resource), contentType)
	if !store.TextLike(contentType) {
		return "", notText, nil
	}
	stored, err := read()
	if err != nil {
		return "", "", err
	}
	text, _, err := store.DecodeText(stored, encoding)
	if err != nil {
		return "", notText, nil
	}
	return text, "", nil
}

// unifiedDiff writes a diff in the unified format, with three lines of
// context around each change. Never build a hunk larger than the reply.
func unifiedDiff(diff textDiff, from, to int) (string, bool) {
	var out strings.Builder
	fmt.Fprintf(&out, "--- version %d\n+++ version %d\n", from, to)
	// The line each side is at: the last one written or folded away.
	oldAt, newAt := 0, 0
	lines := diff.Lines
	for len(lines) > 0 {
		if lines[0].Kind == "fold" {
			oldAt += lines[0].Skipped
			newAt += lines[0].Skipped
			lines = lines[1:]
			continue
		}
		end := 0
		oldCount, newCount := 0, 0
		for end < len(lines) && lines[end].Kind != "fold" {
			switch lines[end].Kind {
			case "=":
				oldCount++
				newCount++
			case "-":
				oldCount++
			case "+":
				newCount++
			}
			end++
		}
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", hunkRange(oldAt, oldCount), hunkRange(newAt, newCount))
		for _, line := range lines[:end] {
			if out.Len()+len(line.Text)+2 > mcpReadChunk {
				return mcpDiffPreview(diff, from, to), true
			}
			mark := line.Kind
			if mark == "=" {
				mark = " "
			}
			out.WriteString(mark)
			out.WriteString(line.Text)
			out.WriteByte('\n')
		}
		oldAt += oldCount
		newAt += newCount
		lines = lines[end:]
	}
	return out.String(), false
}

// Drop context first: a single unchanged line can exhaust the entire budget.
// Keep the original line numbers and signs so the caller can locate excerpts.
func mcpDiffPreview(diff textDiff, from, to int) string {
	var out strings.Builder
	fmt.Fprintf(&out, "--- version %d\n+++ version %d\n[truncated preview, changed lines only]\n", from, to)
	const more = "[more changes omitted]\n"
	for i, line := range diff.Lines {
		if line.Kind != "-" && line.Kind != "+" {
			continue
		}
		text := line.Text
		const width = 2048
		if len(text) > width {
			// For a replaced long line, show the first difference even if
			// both versions have a very long identical prefix.
			other, kind := i+1, "+"
			if line.Kind == "+" {
				other, kind = i-1, "-"
			}
			prefix := 0
			if other >= 0 && other < len(diff.Lines) && diff.Lines[other].Kind == kind {
				peer := diff.Lines[other].Text
				for prefix < min(len(text), len(peer)) && text[prefix] == peer[prefix] {
					prefix++
				}
			}
			start := min(max(0, prefix-width/2), len(text)-width)
			part := textPart(text, int64(start), width)
			text = part.text
			if part.start > 0 {
				text = "…" + text
			}
			if part.end < part.length {
				text += "…"
			}
		}
		row := fmt.Sprintf("%s%d: %s\n", line.Kind, max(line.Old, line.New), text)
		if out.Len()+len(row)+len(more) > mcpReadChunk {
			out.WriteString(more)
			break
		}
		out.WriteString(row)
	}
	return out.String()
}

// hunkRange is one side of a hunk header: where it starts and how many lines
// it spans. A side with no lines names the line before it, as diff does.
func hunkRange(at, count int) string {
	start := at + 1
	if count == 0 {
		start = at
	}
	if count == 1 {
		return fmt.Sprint(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}
