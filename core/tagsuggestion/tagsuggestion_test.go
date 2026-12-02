package tagsuggestion

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
	teststore "github.com/usememos/memos/store/test"
)

func newTestCollector(t *testing.T) (*Collector, *store.Store) {
	t.Helper()
	storeInstance := teststore.NewTestingStore(context.Background(), t)
	t.Cleanup(func() { _ = storeInstance.Close() })
	return NewCollector(storeInstance), storeInstance
}

func createTagUser(t *testing.T, storeInstance *store.Store, username string) *store.User {
	t.Helper()
	user, err := storeInstance.CreateUser(context.Background(), &store.User{
		Username: username,
		Email:    username + "@example.com",
	})
	require.NoError(t, err)
	return user
}

func createTaggedMemo(t *testing.T, storeInstance *store.Store, memo *store.Memo) {
	t.Helper()
	if memo.Payload == nil {
		memo.Payload = &storepb.MemoPayload{}
	}
	_, err := storeInstance.CreateMemo(context.Background(), memo)
	require.NoError(t, err)
}

// authenticatedScope mirrors server/api.newMemoAccessScope(user, true) for a
// signed-in caller: public and protected memos plus the caller's own private
// memos and active Space memberships.
func authenticatedScope(userID int32) *store.MemoAccessScope {
	return &store.MemoAccessScope{UserID: &userID, AllowPublic: true, AllowProtected: true}
}

func collectCandidates(t *testing.T, collector *Collector, scope *store.MemoAccessScope, draft string, existing ...string) []string {
	t.Helper()
	tags, err := collector.Candidates(context.Background(), scope, draft, existing)
	require.NoError(t, err)
	return tags
}

// TestCandidatesRespectReadScope is the permission boundary: tags come only
// from memos the viewer can read through the canonical access predicate.
func TestCandidatesRespectReadScope(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	ctx := context.Background()

	owner := createTagUser(t, storeInstance, "cand-scope-owner")
	member := createTagUser(t, storeInstance, "cand-scope-member")
	outside := createTagUser(t, storeInstance, "cand-scope-outside")

	sharedSpace, err := storeInstance.CreateSpace(ctx, &store.Space{UID: "cand-scope-shared", Title: "Shared Space"}, owner.ID)
	require.NoError(t, err)
	invitation, err := storeInstance.CreateSpaceInvitation(ctx, &store.SpaceInvitation{
		SpaceID: sharedSpace.ID,
		UserID:  member.ID,
		Role:    store.SpaceMemberRoleUser,
	}, owner.ID)
	require.NoError(t, err)
	_, err = storeInstance.AcceptSpaceInvitation(ctx, &store.AcceptSpaceInvitation{
		SpaceID: invitation.SpaceID,
		UserID:  invitation.UserID,
	}, invitation.UserID)
	require.NoError(t, err)

	// A second Space the owner created but never shared with the member.
	secretSpace, err := storeInstance.CreateSpace(ctx, &store.Space{UID: "cand-scope-secret", Title: "Owner Only Space"}, owner.ID)
	require.NoError(t, err)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-public", CreatorID: owner.ID, Content: "public note", Visibility: store.Public, Payload: &storepb.MemoPayload{Tags: []string{"public-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-protected", CreatorID: owner.ID, Content: "protected note", Visibility: store.Protected, Payload: &storepb.MemoPayload{Tags: []string{"protected-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-owner-private", CreatorID: owner.ID, Content: "owner private", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"owner-private-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-member-private", CreatorID: member.ID, Content: "member private", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"member-private-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-shared-space", CreatorID: owner.ID, Content: "shared space note", Visibility: store.SpaceAudience, SpaceID: &sharedSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"shared-space-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-scope-secret-space", CreatorID: owner.ID, Content: "secret space note", Visibility: store.SpaceAudience, SpaceID: &secretSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"secret-space-tag"}}})

	for _, tc := range []struct {
		name   string
		user   *store.User
		want   []string
		denied []string
	}{
		{
			name:   "owner sees own private and both owned spaces",
			user:   owner,
			want:   []string{"public-tag", "protected-tag", "owner-private-tag", "shared-space-tag", "secret-space-tag"},
			denied: []string{"member-private-tag"},
		},
		{
			name:   "joined member sees public protected own private and joined space only",
			user:   member,
			want:   []string{"public-tag", "protected-tag", "member-private-tag", "shared-space-tag"},
			denied: []string{"owner-private-tag", "secret-space-tag"},
		},
		{
			name:   "unrelated user sees only public and protected",
			user:   outside,
			want:   []string{"public-tag", "protected-tag"},
			denied: []string{"owner-private-tag", "member-private-tag", "shared-space-tag", "secret-space-tag"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectCandidates(t, collector, authenticatedScope(tc.user.ID), "a draft with no matching vocabulary")
			for _, tag := range tc.want {
				require.Contains(t, got, tag, "a readable tag must be offered")
			}
			for _, tag := range tc.denied {
				require.NotContains(t, got, tag, "a memo outside the read scope must never contribute a tag")
			}
		})
	}
}

// TestCandidatesMergeAndCountAcrossMemos verifies repeated spellings merge and
// usage frequency is counted once per memo.
func TestCandidatesMergeAndCountAcrossMemos(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "cand-merge-owner")
	scope := authenticatedScope(owner.ID)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-merge-1", CreatorID: owner.ID, Content: "one", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "work", "notes"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-merge-2", CreatorID: owner.ID, Content: "two", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "travel"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-merge-3", CreatorID: owner.ID, Content: "three", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work"}}})

	got := collectCandidates(t, collector, scope, "unrelated draft")
	require.Equal(t, []string{"work", "notes", "travel"}, got, "merged by spelling; frequency leads, spelling breaks the frequency tie")

	stats, err := collector.collect(context.Background(), scope)
	require.NoError(t, err)
	counts := make(map[string]int)
	for _, stat := range stats {
		counts[stat.spelling] = stat.memoCount
	}
	require.Equal(t, 3, counts["work"], "a tag repeated inside one memo counts once")
	require.Equal(t, 1, counts["notes"])
	require.Equal(t, 1, counts["travel"])
}

// TestCandidatesRankByRelevanceOverFrequency proves draft relevance dominates
// raw usage: a frequent unrelated tag trails tags the draft names.
func TestCandidatesRankByRelevanceOverFrequency(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "cand-rank-owner")
	scope := authenticatedScope(owner.ID)

	for i := range 5 {
		createTaggedMemo(t, storeInstance, &store.Memo{
			UID: fmt.Sprintf("cand-rank-noise-%d", i), CreatorID: owner.ID, Content: "noise", Visibility: store.Private,
			Payload: &storepb.MemoPayload{Tags: []string{"misc"}},
		})
	}
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-rank-travel", CreatorID: owner.ID, Content: "travel", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"travel"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-rank-kyoto", CreatorID: owner.ID, Content: "kyoto", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"travel/kyoto"}}})

	got := collectCandidates(t, collector, scope, "Travel planning for Kyoto")
	require.Equal(t, []string{"travel", "travel/kyoto", "misc"}, got)
}

// TestRelevanceTermMatching pins the term semantics: whole-tag matches score
// four, hierarchy segments add one, ASCII uses word boundaries, CJK matches by
// substring, and one-rune segments are ignored.
func TestRelevanceTermMatching(t *testing.T) {
	draft := strings.ToLower("Planning a trip to Kyoto, then go exploring. 半马训练在京都")
	require.Equal(t, 4, relevance("planning", draft), "a whole tag matching a draft word scores four")
	require.Equal(t, 1, relevance("travel/kyoto", draft), "only the kyoto hierarchy segment occurs")
	require.Equal(t, 4, relevance("kyoto", draft), "a tag matching a draft word scores the full term")
	require.Equal(t, 4, relevance("go", draft), "the standalone word go matches with boundaries")
	require.Equal(t, 4, relevance("go", strings.ToLower("we go home")), "standalone short word matches with boundaries")
	require.Equal(t, 0, relevance("go", strings.ToLower("going home")), "boundaries reject a prefix match")
	require.Greater(t, relevance("训练", draft), 0, "CJK tags match by substring")
	require.Greater(t, relevance("跑步", strings.ToLower("今天去跑步")), 0, "CJK tag matches its draft")
	require.Equal(t, 0, relevance("x", draft), "one-rune segments are ignored")
	require.Equal(t, 0, relevance("unknown-tag", draft), "a tag absent from the draft scores zero")
}

// TestCandidatesExcludeDraftTags ensures hashtags already in the draft are not
// offered back.
func TestCandidatesExcludeDraftTags(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "cand-draft-owner")
	scope := authenticatedScope(owner.ID)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "cand-draft-1", CreatorID: owner.ID, Content: "one", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "notes"}}})

	got := collectCandidates(t, collector, scope, "Already tagged #work", "work")
	require.Equal(t, []string{"notes"}, got)
}

// TestTrimBudgetCountAndTokens pins the fixed count and token budgets and the
// skip-to-fit behavior for long entries.
func TestTrimBudgetCountAndTokens(t *testing.T) {
	// The count cap binds for many short tags.
	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprintf("tag-%02d", i)
	}
	got := trimBudget(many)
	require.Len(t, got, MaxCandidateCount)
	require.Equal(t, many[:MaxCandidateCount], got)

	// The token cap binds for max-length tags: each 256-byte tag costs 64
	// tokens, so the 1024 budget holds exactly 16.
	long := make([]string, 20)
	for i := range long {
		base := fmt.Sprintf("long-%02d-", i)
		long[i] = base + strings.Repeat("x", 256-len(base))
		require.Len(t, long[i], 256)
		require.Equal(t, 64, tokenCost(long[i]))
	}
	got = trimBudget(long)
	require.Len(t, got, 16)
	tokens := 0
	for _, tag := range got {
		tokens += tokenCost(tag)
	}
	require.Equal(t, MaxCandidateTokens, tokens)

	// An entry that does not fit the remaining budget is skipped while a later
	// shorter entry still fills the list.
	skippy := make([]string, 0, 18)
	for i := range 15 {
		base := fmt.Sprintf("fill-%02d-", i)
		skippy = append(skippy, base+strings.Repeat("a", 256-len(base)))
	}
	mid := "mid-" + strings.Repeat("m", 156) // 160 bytes -> 40 tokens
	require.Len(t, mid, 160)
	skippy = append(skippy, mid)
	tooLong := "big-" + strings.Repeat("z", 252) // 256 bytes -> 64 tokens
	require.Len(t, tooLong, 256)
	skippy = append(skippy, tooLong, "q")
	got = trimBudget(skippy)
	require.NotContains(t, got, tooLong, "a tag over the remaining budget is skipped")
	require.Contains(t, got, "q", "a later short tag still fits after the skip")
	tokens = 0
	for _, tag := range got {
		tokens += tokenCost(tag)
	}
	require.LessOrEqual(t, tokens, MaxCandidateTokens)
	require.LessOrEqual(t, len(got), MaxCandidateCount)
}

func TestTokenCost(t *testing.T) {
	// Four bytes approximate one token, rounded up so a tag always costs at least one.
	require.Equal(t, 1, tokenCost("a"))
	require.Equal(t, 1, tokenCost("ab"))
	require.Equal(t, 1, tokenCost("abcd"))
	require.Equal(t, 2, tokenCost("abcde"))
	require.Equal(t, 64, tokenCost(strings.Repeat("a", 256)))
}

func TestValidTagGrammar(t *testing.T) {
	require.True(t, ValidTag("bug"))
	require.True(t, ValidTag("工作/会议"))
	require.True(t, ValidTag("travel/kyoto"))
	require.True(t, ValidTag("my-reading"))
	require.True(t, ValidTag("跑步"))
	require.False(t, ValidTag(""))
	require.False(t, ValidTag("two words"))
	require.False(t, ValidTag("#bug"), "callers pass values without the leading hash")
	require.False(t, ValidTag(strings.Repeat("a", 257)))
}

// TestCandidatesFailClosed ensures a missing authorization scope or store never
// yields vocabulary (and so never sends an unfiltered corpus to the model).
func TestCandidatesFailClosed(t *testing.T) {
	collector, _ := newTestCollector(t)
	_, err := collector.Candidates(context.Background(), nil, "draft", nil)
	require.Error(t, err)

	var nilCollector *Collector
	_, err = nilCollector.Candidates(context.Background(), authenticatedScope(1), "draft", nil)
	require.Error(t, err)
}
