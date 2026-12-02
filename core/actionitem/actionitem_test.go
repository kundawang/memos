package actionitem

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const meetingNotes = `周三站会纪要

1. 周三上午先完成数据库备份，备份完成后再通知全体用户维护窗口。
2. 周五前修复登录页在 Safari 上的跳转问题。
`

func TestBoundContent(t *testing.T) {
	t.Run("keeps short content", func(t *testing.T) {
		got, truncated := BoundContent("short note")
		require.False(t, truncated)
		require.Equal(t, "short note", got)
	})

	t.Run("truncates at a rune boundary", func(t *testing.T) {
		content := strings.Repeat("中", MaxContentRunes+50)
		got, truncated := BoundContent(content)
		require.True(t, truncated)
		require.Equal(t, MaxContentRunes, len([]rune(got)))
		require.Equal(t, string([]rune(content)[:MaxContentRunes]), got)
	})
}

func TestNormalizeText(t *testing.T) {
	cases := map[string]string{
		"  back up   the database ":  "back up the database",
		"- [ ] Back up Wednesday":    "Back up Wednesday",
		"* [x] Notify users":         "Notify users",
		"1. Fix the Safari redirect": "Fix the Safari redirect",
		"2) 通知全体用户":                  "通知全体用户",
		"-   周三先备份":                  "周三先备份",
		"line one\nline two\tthree":  "line one line two three",
		"[ ] bare checkbox":          "bare checkbox",
	}
	for input, want := range cases {
		require.Equal(t, want, NormalizeText(input), input)
	}
}

func TestDedupeKey(t *testing.T) {
	require.Equal(t, DedupeKey("Back up Wednesday."), DedupeKey("back up wednesday"))
	require.Equal(t, DedupeKey("周三先备份。"), DedupeKey("周三先备份"))
	require.NotEqual(t, DedupeKey("backup on Wednesday"), DedupeKey("notify users"))
}

func TestBuildCandidates(t *testing.T) {
	t.Run("normalizes dedupes and resolves snippets", func(t *testing.T) {
		drafts := []Draft{
			{Text: "- [ ] 周三先完成备份", SourceSnippet: "周三上午先完成数据库备份"},
			{Text: "备份完成后通知用户", SourceSnippet: "备份完成后再通知全体用户维护窗口"},
			{Text: "周三先完成备份。", SourceSnippet: "周三上午先完成数据库备份"},
			{Text: "周五前修复 Safari 登录跳转", SourceSnippet: "周五前修复登录页在 Safari 上的跳转问题"},
			{Text: "   ", SourceSnippet: "blank"},
		}
		candidates, err := BuildCandidates(meetingNotes, drafts)
		require.NoError(t, err)
		require.Len(t, candidates, 3)
		require.Equal(t, "周三先完成备份", candidates[0].Text)
		require.Contains(t, candidates[0].SourceSnippet, "周三上午先完成数据库备份")
		require.Equal(t, "备份完成后通知用户", candidates[1].Text)
		require.Contains(t, candidates[1].SourceSnippet, "备份完成后再通知全体用户维护窗口")
		require.Equal(t, "周五前修复 Safari 登录跳转", candidates[2].Text)
		require.Contains(t, candidates[2].SourceSnippet, "周五前修复登录页在 Safari 上的跳转问题")
	})

	t.Run("reports too many raw items", func(t *testing.T) {
		drafts := make([]Draft, MaxCandidates+1)
		for i := range drafts {
			drafts[i] = Draft{Text: "task", SourceSnippet: ""}
		}
		_, err := BuildCandidates(meetingNotes, drafts)
		var diag *ExtractionError
		require.ErrorAs(t, err, &diag)
		require.Equal(t, IssueTooMany, diag.Issue)
		require.Equal(t, MaxCandidates+1, diag.Received)
		require.Equal(t, MaxCandidates, diag.Limit)
	})

	t.Run("reports empty when every item is blank", func(t *testing.T) {
		_, err := BuildCandidates(meetingNotes, []Draft{{Text: "  "}, {Text: "- [ ]"}})
		var diag *ExtractionError
		require.ErrorAs(t, err, &diag)
		require.Equal(t, IssueEmpty, diag.Issue)
	})

	t.Run("reports an over-long item", func(t *testing.T) {
		_, err := BuildCandidates(meetingNotes, []Draft{{Text: strings.Repeat("行", MaxTextRunes+1)}})
		var diag *ExtractionError
		require.ErrorAs(t, err, &diag)
		require.Equal(t, IssueInvalid, diag.Issue)
		require.Equal(t, 0, diag.ItemIndex)
	})

	t.Run("drops an unverifiable snippet instead of fabricating one", func(t *testing.T) {
		candidates, err := BuildCandidates(meetingNotes, []Draft{
			{Text: "some unrelated task", SourceSnippet: "this quote does not exist in the memo at all"},
		})
		require.NoError(t, err)
		require.Len(t, candidates, 1)
		require.Empty(t, candidates[0].SourceSnippet)
	})
}

func TestVersionFingerprint(t *testing.T) {
	token := VersionFingerprint(meetingNotes)
	require.True(t, VersionMatches(token, meetingNotes))
	require.False(t, VersionMatches(token, meetingNotes+"\n更动"))
	require.False(t, VersionMatches("", meetingNotes))
	require.False(t, VersionMatches("ai-action-v1:deadbeef", meetingNotes))
	// Same-second timestamp edits still change the content fingerprint.
	edited := strings.Replace(meetingNotes, "备份", "备份作业", 1)
	require.NotEqual(t, token, VersionFingerprint(edited))
}

func TestAppendChecklist(t *testing.T) {
	t.Run("appends a separate checklist preserving the original", func(t *testing.T) {
		content := "周三站会纪要\n\n周三先备份，再通知用户。\n"
		next, count, err := AppendChecklist(content, []string{"周三先备份", "通知用户"})
		require.NoError(t, err)
		require.Equal(t, 2, count)
		require.True(t, strings.HasPrefix(next, "周三站会纪要\n\n周三先备份，再通知用户。"), "original content must be preserved verbatim")
		require.Contains(t, next, "\n\n## Action items\n\n- [ ] 周三先备份\n- [ ] 通知用户\n")
		// The original trailing newline is not duplicated into the prefix.
		require.NotContains(t, next, "通知用户。\n\n\n")
	})

	t.Run("handles empty original content", func(t *testing.T) {
		next, count, err := AppendChecklist("", []string{"first task"})
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.Equal(t, "## Action items\n\n- [ ] first task\n", next)
	})

	t.Run("deduplicates selected texts defensively", func(t *testing.T) {
		next, count, err := AppendChecklist("notes", []string{"Back up", "back up.", "Notify"})
		require.NoError(t, err)
		require.Equal(t, 2, count)
		require.Contains(t, next, "- [ ] Back up\n- [ ] Notify\n")
	})

	t.Run("rejects empty selection and excess", func(t *testing.T) {
		_, _, err := AppendChecklist("notes", nil)
		require.Error(t, err)

		texts := make([]string, MaxSelectedItems+1)
		for i := range texts {
			texts[i] = "task"
		}
		_, _, err = AppendChecklist("notes", texts)
		var diag *ExtractionError
		require.ErrorAs(t, err, &diag)
		require.Equal(t, IssueTooMany, diag.Issue)
	})

	t.Run("rejects blank selected text", func(t *testing.T) {
		_, _, err := AppendChecklist("notes", []string{"  "})
		var diag *ExtractionError
		require.ErrorAs(t, err, &diag)
		require.Equal(t, IssueInvalid, diag.Issue)
	})
}
