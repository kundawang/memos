package test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// homeFeedFixture holds the two users and two Spaces shared by the home feed
// exclusion tests.
type homeFeedFixture struct {
	userA *store.User
	userB *store.User
	// dream is the Space user A hides from their personal home feed.
	dream *apipb.Space
	// shared stays visible for every member.
	shared *apipb.Space
}

func setupHomeFeedFixture(ctx context.Context, t *testing.T, ts *TestService) homeFeedFixture {
	t.Helper()

	userA, err := ts.CreateRegularUser(ctx, "home-feed-user-a")
	require.NoError(t, err)
	userB, err := ts.CreateRegularUser(ctx, "home-feed-user-b")
	require.NoError(t, err)

	dream, err := ts.Service.CreateSpace(ts.CreateUserContext(ctx, userA.ID), &apipb.CreateSpaceRequest{
		SpaceId: "dream",
		Space:   &apipb.Space{Title: "Dream"},
	})
	require.NoError(t, err)
	shared, err := ts.Service.CreateSpace(ts.CreateUserContext(ctx, userB.ID), &apipb.CreateSpaceRequest{
		SpaceId: "shared",
		Space:   &apipb.Space{Title: "Shared"},
	})
	require.NoError(t, err)

	// Both users are active members of both Spaces, so a SPACE-audience memo is
	// readable by each of them without the exclusion.
	for _, space := range []*apipb.Space{dream, shared} {
		owner := userA
		if space.Name == shared.Name {
			owner = userB
		}
		invitee := userB
		if space.Name == shared.Name {
			invitee = userA
		}
		_, err := ts.InviteAndAcceptSpaceMember(ctx, &store.SpaceMember{
			SpaceID: mustSpaceID(ctx, t, ts, space.Name),
			UserID:  invitee.ID,
			Role:    store.SpaceMemberRoleUser,
		}, owner.ID)
		require.NoError(t, err)
	}

	return homeFeedFixture{userA: userA, userB: userB, dream: dream, shared: shared}
}

func mustSpaceID(ctx context.Context, t *testing.T, ts *TestService, name string) int32 {
	t.Helper()
	uid := name[len("spaces/"):]
	space, err := ts.Store.GetSpace(ctx, &store.FindSpace{UID: &uid})
	require.NoError(t, err)
	require.NotNil(t, space)
	return space.ID
}

// alignMemoCreatedTimestamps forces the given memos to share one created_ts,
// exercising the id DESC tie-breaker instead of relying on wall-clock order.
func alignMemoCreatedTimestamps(ctx context.Context, t *testing.T, ts *TestService, memoNames ...string) int64 {
	t.Helper()
	var tsValue int64
	for index, name := range memoNames {
		uid := name[len("memos/"):]
		memo, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &uid})
		require.NoError(t, err)
		require.NotNil(t, memo)
		if index == 0 {
			tsValue = memo.CreatedTs
		}
		require.NoError(t, ts.Store.UpdateMemo(ctx, &store.UpdateMemo{ID: memo.ID, CreatedTs: &tsValue}))
	}
	return tsValue
}

func fieldMask(paths ...string) *fieldmaskpb.FieldMask {
	return &fieldmaskpb.FieldMask{Paths: paths}
}

func createSpaceMemo(ctx context.Context, t *testing.T, ts *TestService, userID int32, spaceName, content string) *apipb.Memo {
	t.Helper()
	memo, err := ts.Service.CreateMemo(ts.CreateUserContext(ctx, userID), &apipb.CreateMemoRequest{
		Memo: &apipb.Memo{
			Content:    content,
			Visibility: apipb.Visibility_SPACE,
			Space:      &spaceName,
		},
	})
	require.NoError(t, err)
	return memo
}

func listNames(resp *apipb.ListMemosResponse) []string {
	names := make([]string, 0, len(resp.Memos))
	for _, memo := range resp.Memos {
		names = append(names, memo.Name)
	}
	return names
}

// TestHomeFeedSpaceExclusion verifies that one member can hide a Space from
// their personal home feed while direct Space views, search and the other
// member's home feed keep showing every memo.
func TestHomeFeedSpaceExclusion(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	fixture := setupHomeFeedFixture(ctx, t, ts)
	actx := ts.CreateUserContext(ctx, fixture.userA.ID)
	bctx := ts.CreateUserContext(ctx, fixture.userB.ID)

	dreamMemo := createSpaceMemo(ctx, t, ts, fixture.userA.ID, fixture.dream.Name, "a dream record")
	sharedMemo := createSpaceMemo(ctx, t, ts, fixture.userB.ID, fixture.shared.Name, "a shared record")
	// An unassigned memo must survive an exclusion regardless of the NOT IN
	// NULL semantics.
	unassigned, err := ts.Service.CreateMemo(actx, &apipb.CreateMemoRequest{
		Memo: &apipb.Memo{Content: "unassigned note", Visibility: apipb.Visibility_PRIVATE},
	})
	require.NoError(t, err)
	alignMemoCreatedTimestamps(ctx, t, ts, dreamMemo.Name, sharedMemo.Name, unassigned.Name)

	// Before any setting, user A's home feed contains all three records.
	before, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: 50})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{dreamMemo.Name, sharedMemo.Name, unassigned.Name}, listNames(before))

	// User A hides the Dream Space from their home feed.
	settingName := "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES"
	updated, err := ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: settingName,
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{fixture.dream.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)
	require.Equal(t, []string{fixture.dream.Name}, updated.GetHomeFeedSpacesSetting().GetSpaces())

	// User A's home feed drops the Dream memo but keeps the shared and
	// unassigned ones.
	after, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: 50})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{sharedMemo.Name, unassigned.Name}, listNames(after))
	require.NotContains(t, listNames(after), dreamMemo.Name)

	// A plain request without home_feed ignores the setting, as do direct
	// Space timelines and search.
	plain, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{PageSize: 50})
	require.NoError(t, err)
	require.Contains(t, listNames(plain), dreamMemo.Name)

	direct, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{
		PageSize: 50,
		Filter:   `space == "` + fixture.dream.Name + `"`,
	})
	require.NoError(t, err)
	require.Equal(t, []string{dreamMemo.Name}, listNames(direct))

	search, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{
		PageSize: 50,
		Filter:   `content.contains("dream")`,
	})
	require.NoError(t, err)
	require.Contains(t, listNames(search), dreamMemo.Name)

	// User B never set an exclusion, so their home feed is unchanged.
	other, err := ts.Service.ListMemos(bctx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: 50})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{dreamMemo.Name, sharedMemo.Name}, listNames(other))

	// The personal home count uses the same filter. GetUserStats counts one
	// creator's memos, so only user A's own records are in scope: the hidden
	// Dream memo drops out and the unassigned note remains.
	stats, err := ts.Service.GetUserStats(actx, &apipb.GetUserStatsRequest{
		Name:     "users/" + fixture.userA.Username,
		HomeFeed: true,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), stats.TotalMemoCount)
	plainStats, err := ts.Service.GetUserStats(actx, &apipb.GetUserStatsRequest{
		Name: "users/" + fixture.userA.Username,
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), plainStats.TotalMemoCount, "without the flag both own memos count, including the Dream one")
	require.Greater(t, plainStats.TotalMemoCount, stats.TotalMemoCount)
}

// TestHomeFeedSpaceExclusionPagination checks that the exclusion predicate is
// applied before LIMIT/OFFSET, including when a new record lands mid-paging.
func TestHomeFeedSpaceExclusionPagination(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	fixture := setupHomeFeedFixture(ctx, t, ts)
	actx := ts.CreateUserContext(ctx, fixture.userA.ID)

	// Four visible (Shared) and two hidden (Dream) memos, all sharing one
	// timestamp so ordering falls back to id DESC.
	visible := make([]*apipb.Memo, 0, 4)
	hidden := make([]*apipb.Memo, 0, 2)
	for i := range 4 {
		visible = append(visible, createSpaceMemo(ctx, t, ts, fixture.userB.ID, fixture.shared.Name, "visible "+string(rune('a'+i))))
	}
	for i := range 2 {
		hidden = append(hidden, createSpaceMemo(ctx, t, ts, fixture.userA.ID, fixture.dream.Name, "hidden "+string(rune('a'+i))))
	}
	allNames := make([]string, 0, len(visible)+len(hidden))
	for _, memo := range slices.Concat(visible, hidden) {
		allNames = append(allNames, memo.Name)
	}
	alignMemoCreatedTimestamps(ctx, t, ts, allNames...)

	_, err := ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{fixture.dream.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)

	const pageSize = 3
	first, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: pageSize})
	require.NoError(t, err)
	require.Len(t, first.Memos, pageSize)
	require.NotEmpty(t, first.NextPageToken)
	for _, memo := range first.Memos {
		require.NotContains(t, []string{hidden[0].Name, hidden[1].Name}, memo.Name)
	}

	// A new hidden record appears while the client holds the first page token.
	intruder := createSpaceMemo(ctx, t, ts, fixture.userA.ID, fixture.dream.Name, "hidden intruder")
	alignMemoCreatedTimestamps(ctx, t, ts, slices.Concat(allNames, []string{intruder.Name})...)

	second, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: pageSize, PageToken: first.NextPageToken})
	require.NoError(t, err)
	require.Len(t, second.Memos, 1, "only the remaining visible memo is on the last page")
	require.Empty(t, second.NextPageToken)
	for _, memo := range slices.Concat(first.Memos, second.Memos) {
		require.NotContains(t, []string{hidden[0].Name, hidden[1].Name, intruder.Name}, memo.Name)
	}

	// Without the flag the hidden memos and the intruder are all reachable.
	plain, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{PageSize: 50})
	require.NoError(t, err)
	for _, name := range []string{hidden[0].Name, hidden[1].Name, intruder.Name} {
		require.Contains(t, listNames(plain), name)
	}
}

// TestHomeFeedSpaceExclusionCleanup verifies that leaving a Space or deleting
// it removes the stale exclusion, and that unknown settings keep default
// visibility.
func TestHomeFeedSpaceExclusionCleanup(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	fixture := setupHomeFeedFixture(ctx, t, ts)
	actx := ts.CreateUserContext(ctx, fixture.userA.ID)

	// User A hides Shared, where they are a plain USER and so can leave.
	_, err := ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{fixture.shared.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)

	memo := createSpaceMemo(ctx, t, ts, fixture.userB.ID, fixture.shared.Name, "shared before leave")
	excluded, err := ts.Service.ListMemos(actx, &apipb.ListMemosRequest{HomeFeed: true, PageSize: 50})
	require.NoError(t, err)
	require.NotContains(t, listNames(excluded), memo.Name)

	// Leaving the Space cleans the setting up. The memo becomes unreadable via
	// the SPACE audience anyway, but the stored exclusion must not linger.
	members, err := ts.Service.ListSpaceMembers(actx, &apipb.ListSpaceMembersRequest{Parent: fixture.shared.Name})
	require.NoError(t, err)
	var ownMember *apipb.SpaceMember
	for _, member := range members.SpaceMembers {
		if member.User == "users/"+fixture.userA.Username {
			ownMember = member
		}
	}
	require.NotNil(t, ownMember)
	_, err = ts.Service.DeleteSpaceMember(actx, &apipb.DeleteSpaceMemberRequest{Name: ownMember.Name})
	require.NoError(t, err)

	setting, err := ts.Service.GetUserSetting(actx, &apipb.GetUserSettingRequest{
		Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
	})
	require.NoError(t, err)
	require.Empty(t, setting.GetHomeFeedSpacesSetting().GetSpaces())

	// Deleting a Space also clears every remaining reference. User B, admin of
	// Shared, hides it first and then deletes the Space.
	bctx := ts.CreateUserContext(ctx, fixture.userB.ID)
	_, err = ts.Service.UpdateUserSetting(bctx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userB.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{fixture.shared.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)
	_, err = ts.Service.DeleteSpace(bctx, &apipb.DeleteSpaceRequest{Name: fixture.shared.Name})
	require.NoError(t, err)
	setting, err = ts.Service.GetUserSetting(bctx, &apipb.GetUserSettingRequest{
		Name: "users/" + fixture.userB.Username + "/settings/HOME_FEED_SPACES",
	})
	require.NoError(t, err)
	require.Empty(t, setting.GetHomeFeedSpacesSetting().GetSpaces())
}

// TestHomeFeedSpacesSettingValidation ensures only active member Spaces are
// accepted and the setting round-trips through ListUserSettings.
func TestHomeFeedSpacesSettingValidation(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	fixture := setupHomeFeedFixture(ctx, t, ts)
	actx := ts.CreateUserContext(ctx, fixture.userA.ID)

	// A non-member Space name is rejected with NotFound.
	foreign, err := ts.Service.CreateSpace(ts.CreateUserContext(ctx, fixture.userB.ID), &apipb.CreateSpaceRequest{
		SpaceId: "foreign",
		Space:   &apipb.Space{Title: "Foreign"},
	})
	require.NoError(t, err)
	_, err = ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{foreign.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.Error(t, err)

	// Clearing the list removes the setting row entirely.
	_, err = ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{fixture.dream.Name, fixture.shared.Name}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)
	listed, err := ts.Service.ListUserSettings(actx, &apipb.ListUserSettingsRequest{Parent: "users/" + fixture.userA.Username})
	require.NoError(t, err)
	var found *apipb.UserSetting
	for _, setting := range listed.UserSettings {
		if setting.GetHomeFeedSpacesSetting() != nil {
			found = setting
		}
	}
	require.NotNil(t, found)
	require.ElementsMatch(t, []string{fixture.dream.Name, fixture.shared.Name}, found.GetHomeFeedSpacesSetting().GetSpaces())

	_, err = ts.Service.UpdateUserSetting(actx, &apipb.UpdateUserSettingRequest{
		UserSetting: &apipb.UserSetting{
			Name: "users/" + fixture.userA.Username + "/settings/HOME_FEED_SPACES",
			Value: &apipb.UserSetting_HomeFeedSpacesSetting_{
				HomeFeedSpacesSetting: &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{}},
			},
		},
		UpdateMask: fieldMask("spaces"),
	})
	require.NoError(t, err)
	stored, err := ts.Store.GetUserSetting(ctx, &store.FindUserSetting{
		UserID: &fixture.userA.ID,
		Key:    storepb.UserSetting_HOME_FEED_SPACES,
	})
	require.NoError(t, err)
	require.Nil(t, stored)
}
