package store

import (
	"context"

	"github.com/pkg/errors"

	storepb "github.com/usememos/memos/proto/gen/store"
)

// GetUserFeedSetting returns the user's opt-in RSS/Atom feed capability
// setting. It returns (nil, nil) when the user has never enabled a feed or the
// setting was revoked by deleting the row.
func (s *Store) GetUserFeedSetting(ctx context.Context, userID int32) (*storepb.UserFeedUserSetting, error) {
	setting, err := s.GetUserSetting(ctx, &FindUserSetting{
		UserID: &userID,
		Key:    storepb.UserSetting_USER_FEED,
	})
	if err != nil {
		return nil, errors.Wrap(err, "get user feed setting")
	}
	if setting == nil {
		return nil, nil
	}
	return setting.GetUserFeed(), nil
}

// UpsertUserFeedSetting stores the user's feed capability token and the time
// it was issued or last rotated.
func (s *Store) UpsertUserFeedSetting(ctx context.Context, userID int32, feed *storepb.UserFeedUserSetting) (*storepb.UserFeedUserSetting, error) {
	if feed == nil || feed.GetToken() == "" {
		return nil, errors.New("user feed setting requires a token")
	}
	setting, err := s.UpsertUserSetting(ctx, &storepb.UserSetting{
		UserId: userID,
		Key:    storepb.UserSetting_USER_FEED,
		Value:  &storepb.UserSetting_UserFeed{UserFeed: feed},
	})
	if err != nil {
		return nil, errors.Wrap(err, "upsert user feed setting")
	}
	return setting.GetUserFeed(), nil
}

// DeleteUserFeedSetting revokes the user's feed by removing its setting row.
// The operation is idempotent: deleting an absent setting is not an error.
func (s *Store) DeleteUserFeedSetting(ctx context.Context, userID int32) error {
	return s.DeleteUserSettings(ctx, &DeleteUserSetting{
		UserID: &userID,
		Key:    storepb.UserSetting_USER_FEED,
	})
}
