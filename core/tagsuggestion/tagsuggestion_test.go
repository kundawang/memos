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

func candidateTags(t *testing.T, collector *Collector, scope *store.MemoAccessScope, draft string, existing ...string) []string {
	t.Helper()
	tags, err := collector.Candidates(context.Background(), scope, draft, existing)
	require.NoError(t, err)
	return tags
}

func scopeFor(userID int32) *store.MemoAccessScope {
	return &store.MemoAccessScope{UserID: &userID, AllowPublic: true, AllowProtected: true}
}

// TestCandidatesRespectReadScope is the permission boundary: tags come only
// from memos the viewer can read through the canonical access predicate.
func TestCandidatesRespectReadScope(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	ctx := context.Background()

	owner := createTagUser(t, storeInstance, "scope-owner")
	member := createTagUser(t, storeInstance, "scope-member")
	outsider := createTagUser(t, storeInstance, "scope-outsider")

	shared, err := storeInstance.CreateSpace(ctx, &store.Space{UID: "scope-shared-space", Title: "Shared Space"}, owner.ID)
	require.NoError(t, err)
	invitation, err := storeInstance.CreateSpaceInvitation(ctx, &store.SpaceInvitation{
		SpaceID: shared.ID,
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
	secretSpace, err := storeInstance.CreateSpace(ctx, &store.Space{UID: "scope-secret-space", Title: "Owner Only Space"}, owner.ID)
	require.NoError(t, err)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-public", CreatorID: owner.ID, Content: "public", Visibility: store.Public, Payload: &storepb.MemoPayload{Tags: []string{"public-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-protected", CreatorID: owner.ID, Content: "protected", Visibility: store.Protected, Payload: &storepb.MemoPayload{Tags: []string{"protected-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-owner-private", CreatorID: owner.ID, Content: "private", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"owner-private-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-member-private", CreatorID: member.ID, Content: "member private", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"member-private-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-shared-space-memo", CreatorID: owner.ID, Content: "space", Visibility: store.SpaceAudience, SpaceID: &shared.ID, Payload: &storepb.MemoPayload{Tags: []string{"shared-space-tag"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "scope-secret-space-memo", CreatorID: owner.ID, Content: "secret space", Visibility: store.SpaceAudience, SpaceID: &secretSpace.ID, Payload: &storepb.MemoPayload{Tags: []string{"secret-space-tag"}}})

	for _, tc := range []struct {
		name   string
		user   *store.User
		want   []string
		denied []string
	}{
		{
			name:   "owner sees own private and both spaces",
			user:   owner,
			want:   []string{"public-tag", "protected-tag", "owner-private-tag", "shared-space-tag", "secret-space-tag"},
			denied: []string{"member-private-tag"},
		},
		{
			name:   "space member sees public, protected, own private and joined space",
			user:   member,
			want:   []string{"public-tag", "protected-tag", "member-private-tag", "shared-space-tag"},
			denied: []string{"owner-private-tag", "secret-space-tag"},
		},
		{
			name:   "outsider sees only public and protected",
			user:   outsider,
			want:   []string{"public-tag", "protected-tag"},
			denied: []string{"owner-private-tag", "member-private-tag", "shared-space-tag", "secret-space-tag"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := candidateTags(t, collector, scopeFor(tc.user.ID), "a draft with no matching vocabulary")
			for _, tag := range tc.want {
				require.Contains(t, got, tag, "readable tag should be offered")
			}
			for _, tag := range tc.denied {
				require.NotContains(t, got, tag, "a memo outside the read scope must not contribute")
			}
		})
	}
}

// TestCandidatesMergeAndCountAcrossMemos verifies repeated spellings merge and
// usage frequency is counted per memo.
func TestCandidatesMergeAndCountAcrossMemos(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "merge-owner")
	scope := scopeFor(owner.ID)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "merge-1", CreatorID: owner.ID, Content: "one", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "work", "notes"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "merge-2", CreatorID: owner.ID, Content: "two", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "travel"}}})
	createTaggedMemo(t, storeInstance, &store.Memo{UID: "merge-3", CreatorID: owner.ID, Content: "three", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work"}}})

	got := candidateTags(t, collector, scope, "unrelated draft")
	require.Equal(t, []string{"work", "notes", "travel"}, got, "merged by spelling; frequency first, spelling breaks the frequency tie")

	stats, err := collector.collect(context.Background(), scope)
	require.NoError(t, err)
	counts := make(map[string]int)
	for _, stat := range stats {
		counts[stat.spelling] = stat.memoCount
	}
	require.Equal(t, 3, counts["work"], "one memo carrying the tag twice counts once")
	require.Equal(t, 1, counts["notes"])
	require.Equal(t, 1, counts["travel"])
}

// TestCandidatesRankByRelevanceOverFrequency proves draft relevance dominates
// raw usage: a frequent unrelated tag trails tags the draft names.
func TestCandidatesRankByRelevanceOverFrequency(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "rank-owner")
	scope := scopeFor(owner.ID)

	for i := range 5 {
		createTaggedMemo(t, storeInstance, &store.Memo{
			UID: fmt.Sprintf("rank-noise-%d", i), CreatorID: owner.ID, Content: "noise", Visibility: store.Private,
			Payload: &storepb.MemoPayload{Tags: []string{"misc"}},
		})
	}
	createTaggedMemo(t, storeInstance, &store.Memo{
		UID: "rank-travel", CreatorID: owner.ID, Content: "travel", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"travel"}},
	})
	createTaggedMemo(t, storeInstance, &store.Memo{
		UID: "rank-kyoto", CreatorID: owner.ID, Content: "kyoto", Visibility: store.Private,
		Payload: &storepb.MemoPayload{Tags: []string{"travel/kyoto"}},
	})

	got := candidateTags(t, collector, scope, "Travel planning for Kyoto")
	require.Equal(t, []string{"travel", "travel/kyoto", "misc"}, got)
}

// TestRelevanceBoundaries checks term matching semantics, including CJK
// substring matching and ASCII word boundaries.
func TestRelevanceBoundaries(t *testing.T) {
	draft := strings.ToLower("Planning a trip to Kyoto, then go exploring. 半马训练在京都")
	require.Greater(t, relevance("planning", draft), 0, "a draft word matches")
	require.Equal(t, 4, relevance("planning", draft), "a whole-tag term match scores four")
	require.Equal(t, 1, relevance("travel/kyoto", draft), "only the kyoto hierarchy segment occurs; travel is absent")
	require.Equal(t, 4, relevance("kyoto", draft), "a tag matching a draft word scores the full term")
	require.Equal(t, 4, relevance("go", draft), "the standalone word 'go' in the draft matches with boundaries")
	require.Equal(t, 4, relevance("go", strings.ToLower("we go home")), "standalone short word matches with boundaries")
	require.Equal(t, 0, relevance("go", strings.ToLower("going home")), "no boundary: go is a prefix of going")
	require.Greater(t, relevance("训练", draft), 0, "CJK tags match by substring")
	require.Greater(t, relevance("跑步", strings.ToLower("今天去跑步")), 0, "CJK tag matches its draft")
	require.Equal(t, 0, relevance("x", draft), "one-rune segments are ignored")
}

// TestCandidatesExcludeDraftTags ensures hashtags already in the draft are not
// offered back.
func TestCandidatesExcludeDraftTags(t *testing.T) {
	collector, storeInstance := newTestCollector(t)
	owner := createTagUser(t, storeInstance, "draft-owner")
	scope := scopeFor(owner.ID)

	createTaggedMemo(t, storeInstance, &store.Memo{UID: "draft-1", CreatorID: owner.ID, Content: "one", Visibility: store.Private, Payload: &storepb.MemoPayload{Tags: []string{"work", "notes"}}})

	got := candidateTags(t, collector, scope, "Already tagged #work", "work")
	require.Equal(t, []string{"notes"}, got)
}

// TestTrimBudgetCountAndTokens pins the fixed count and token budgets and the
// skip-to-fit behavior for long entries.
func TestTrimBudgetCountAndTokens(t *testing.T) {
	// Count cap binds for many short tags.
	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprintf("tag-%02d", i)
	}
	got := trimBudget(many)
	require.Len(t, got, MaxCandidateCount)
	require.Equal(t, many[:MaxCandidateCount], got)

	// Token cap binds for max-length tags: each 256-byte tag costs 64 tokens,
	// so the 1024 budget holds exactly 16 and every later one is skipped.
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
	// shorter entry still fills the list. Fifteen max-cost tags (960 tokens)
	// plus one 160-byte tag (40 tokens) leave 24 tokens; a 256-byte tag (64)
	// cannot fit, but a one-byte tag (1) can.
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

func TestValidTag(t *testing.T) {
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

func TestCandidatesRequiresScope(t *testing.T) {
	collector, _ := newTestCollector(t)
	_, err := collector.Candidates(context.Background(), nil, "draft", nil)
	require.Error(t, err)
}
