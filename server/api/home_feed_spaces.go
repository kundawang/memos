package api

import (
	"context"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// getHomeFeedSpacesSetting reads the user's home feed exclusions and returns
// them as Space resource names. Stored entries that no longer point at a Space
// the user actively belongs to are pruned on read, so leaving or losing a
// Space membership is reflected without a separate write.
func (s *APIService) getHomeFeedSpacesSetting(ctx context.Context, user *store.User) (*apipb.UserSetting_HomeFeedSpacesSetting, error) {
	spaceIDs, err := s.Store.GetUserExcludedHomeFeedSpaceIDs(ctx, user.ID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get home feed spaces setting: %v", err)
	}
	if len(spaceIDs) == 0 {
		return &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: []string{}}, nil
	}
	spaces, err := s.Store.ListSpaces(ctx, &store.FindSpace{IDList: spaceIDs, MemberUserID: &user.ID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to resolve home feed spaces: %v", err)
	}
	names := make([]string, 0, len(spaces))
	for _, space := range spaces {
		names = append(names, buildSpaceName(space.UID))
	}
	return &apipb.UserSetting_HomeFeedSpacesSetting{Spaces: names}, nil
}

// resolveHomeFeedSpaceIDs validates Space resource names against the caller's
// active memberships and returns their internal IDs. A non-member receives the
// same NotFound as every other Space lookup, and duplicate names collapse to
// one entry.
func (s *APIService) resolveHomeFeedSpaceIDs(ctx context.Context, names []string, userID int32) ([]int32, error) {
	spaceIDs := make([]int32, 0, len(names))
	for _, name := range names {
		space, err := s.resolveWritableSpaceByName(ctx, name, userID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(spaceIDs, space.ID) {
			spaceIDs = append(spaceIDs, space.ID)
		}
	}
	return spaceIDs, nil
}

// applyHomeFeedSpaceExclusion adds the caller's home feed Space exclusions to
// memoFind. The predicate is applied inside the store query before
// LIMIT/OFFSET, so listing, pagination and counts share one filter.
func (s *APIService) applyHomeFeedSpaceExclusion(ctx context.Context, memoFind *store.FindMemo, user *store.User) error {
	spaceIDs, err := s.Store.GetUserExcludedHomeFeedSpaceIDs(ctx, user.ID)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to get home feed spaces setting: %v", err)
	}
	if len(spaceIDs) == 0 {
		return nil
	}
	// Keep only Spaces the user still actively belongs to; membership loss or
	// Space deletion makes a stored exclusion inert until it is cleaned up.
	spaces, err := s.Store.ListSpaces(ctx, &store.FindSpace{IDList: spaceIDs, MemberUserID: &user.ID})
	if err != nil {
		return status.Errorf(codes.Internal, "failed to resolve home feed spaces: %v", err)
	}
	activeIDs := make([]int32, 0, len(spaces))
	for _, space := range spaces {
		activeIDs = append(activeIDs, space.ID)
	}
	if len(activeIDs) > 0 {
		memoFind.ExcludeSpaceIDs = activeIDs
	}
	return nil
}

// updateHomeFeedSpacesSetting validates and stores one user's home feed Space
// exclusions, translating resource names to internal Space IDs.
func (s *APIService) updateHomeFeedSpacesSetting(
	ctx context.Context,
	request *apipb.UpdateUserSettingRequest,
	user *store.User,
) (*apipb.UserSetting, error) {
	incoming := request.UserSetting.GetHomeFeedSpacesSetting()
	if incoming == nil {
		return nil, status.Errorf(codes.InvalidArgument, "home feed spaces setting is required")
	}
	for _, field := range request.UpdateMask.Paths {
		if field != "spaces" {
			return nil, status.Errorf(codes.InvalidArgument, "unsupported update mask path for home feed spaces setting: %s", field)
		}
	}
	spaceIDs, err := s.resolveHomeFeedSpaceIDs(ctx, incoming.Spaces, user.ID)
	if err != nil {
		return nil, err
	}
	if err := s.Store.SetUserExcludedHomeFeedSpaceIDs(ctx, user.ID, spaceIDs); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to upsert home feed spaces setting: %v", err)
	}
	value, err := s.getHomeFeedSpacesSetting(ctx, user)
	if err != nil {
		return nil, err
	}
	return &apipb.UserSetting{
		Name:  BuildUserName(user.Username) + "/settings/" + apipb.UserSetting_Key_name[int32(apipb.UserSetting_HOME_FEED_SPACES)],
		Value: &apipb.UserSetting_HomeFeedSpacesSetting_{HomeFeedSpacesSetting: value},
	}, nil
}

// userSettingIsHomeFeedSpaces reports whether a store setting key holds home
// feed exclusions.
func userSettingIsHomeFeedSpaces(key storepb.UserSetting_Key) bool {
	return key == storepb.UserSetting_HOME_FEED_SPACES
}
