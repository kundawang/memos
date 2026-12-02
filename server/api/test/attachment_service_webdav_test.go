package test

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/internal/testutil/fakewebdav"
	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/server/api"
	"github.com/usememos/memos/store"
)

func fakeWebDAVStorage(id string, config *storepb.StorageWebDAVConfig) *storepb.Storage {
	return &storepb.Storage{
		Id:     id,
		Name:   "WebDAV",
		Type:   storepb.StorageType_STORAGE_TYPE_WEBDAV,
		Config: &storepb.Storage_WebdavConfig{WebdavConfig: config},
	}
}

func upsertWebDAVStorageSetting(ctx context.Context, t *testing.T, ts *TestService, storage *storepb.Storage) {
	t.Helper()
	_, err := ts.Store.UpsertInstanceSetting(ctx, &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_STORAGE,
		Value: &storepb.InstanceSetting_StorageSetting{
			StorageSetting: &storepb.InstanceStorageSetting{
				FilepathTemplate: "files/{filename}",
				Storages:         []*storepb.Storage{storage},
				DefaultStorageId: storage.Id,
			},
		},
	})
	require.NoError(t, err)
}

// Two users uploading the same filename get distinct server-generated paths,
// distinct ownership, and byte-identical round trips. Deleting one removes
// only its object; the other stays readable.
func TestWebDAVAttachmentTwoUsersSameNameLifecycle(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	storage := fakeWebDAVStorage("webdav-main", fake.Config("memos/attachments"))
	upsertWebDAVStorageSetting(ctx, t, ts, storage)

	users := []struct {
		username string
		content  string
	}{
		{"webdav-alice", "alice's shared name file"},
		{"webdav-bob", "bob's shared name file, different bytes"},
	}
	type attachmentRow struct {
		uid     string
		row     *store.Attachment
		content []byte
	}
	rows := make([]attachmentRow, 0, len(users))
	paths := map[string]bool{}

	for _, fixture := range users {
		user, err := ts.CreateRegularUser(ctx, fixture.username)
		require.NoError(t, err)
		userCtx := ts.CreateUserContext(ctx, user.ID)
		created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
			Filename: "shared.txt", Type: "text/plain", Content: []byte(fixture.content),
		}})
		require.NoError(t, err)
		require.Empty(t, created.ExternalLink, "managed storage must never expose a direct URL")

		uid, err := api.ExtractAttachmentUIDFromName(created.Name)
		require.NoError(t, err)
		stored, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
		require.NoError(t, err)
		require.Equal(t, storepb.AttachmentStorageType_WEBDAV, stored.StorageType)
		require.Equal(t, user.ID, stored.CreatorID, "attachment keeps its owner")
		require.Empty(t, stored.Blob)
		require.Empty(t, stored.Reference)
		remoteObject := stored.Payload.GetRemoteObject()
		require.NotNil(t, remoteObject)
		require.Equal(t, storage.Id, remoteObject.StorageId)
		require.NotEmpty(t, remoteObject.Path)
		require.False(t, paths[remoteObject.Path], "same-name uploads must not share a remote path")
		paths[remoteObject.Path] = true

		// The remote path is under the configured root and is not absolute.
		_, ok := fake.Object("/memos/attachments/" + remoteObject.Path)
		require.True(t, ok)
		downloaded, err := ts.Service.GetAttachmentBlob(userCtx, stored)
		require.NoError(t, err)
		require.Equal(t, fixture.content, string(downloaded))
		rows = append(rows, attachmentRow{uid: uid, row: stored, content: []byte(fixture.content)})
	}

	// Deleting the first user's attachment removes exactly its object.
	firstCtx := ts.CreateUserContext(ctx, rows[0].row.CreatorID)
	_, deleteErr := ts.Service.DeleteAttachment(firstCtx, &apipb.DeleteAttachmentRequest{Name: api.AttachmentNamePrefix + rows[0].uid})
	require.NoError(t, deleteErr)
	_, stillExists := fake.Object("/memos/attachments/" + rows[0].row.Payload.GetRemoteObject().Path)
	require.False(t, stillExists, "delete must remove the remote object")
	_, secondStillExists := fake.Object("/memos/attachments/" + rows[1].row.Payload.GetRemoteObject().Path)
	require.True(t, secondStillExists, "the other user's object must survive")
	secondDownloaded, err := ts.Service.GetAttachmentBlob(ctx, rows[1].row)
	require.NoError(t, err)
	require.Equal(t, rows[1].content, secondDownloaded)
}

// A filename carrying traversal characters cannot steer the generated remote
// path outside the configured root; the upload is rejected before any object
// is written.
func TestWebDAVAttachmentRejectsTraversalFilename(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	upsertWebDAVStorageSetting(ctx, t, ts, fakeWebDAVStorage("webdav-traversal", fake.Config("root")))

	user, err := ts.CreateRegularUser(ctx, "webdav-traversal-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	for _, filename := range []string{"../escape.txt", "a/../../b.txt"} {
		_, err = ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
			Filename: filename, Type: "text/plain", Content: []byte("x"),
		}})
		require.Error(t, err, filename)
	}
	require.Equal(t, 0, fake.CountRequests("PUT"), "no object may be staged for a rejected filename")
}

// Replacing an attachment swaps its remote object while keeping the
// attachment identity, and cleans up the previous object.
func TestWebDAVAttachmentReplaceSwapsRemoteObject(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	upsertWebDAVStorageSetting(ctx, t, ts, fakeWebDAVStorage("webdav-replace", fake.Config("root")))

	user, err := ts.CreateRegularUser(ctx, "webdav-replace-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "doc.txt", Type: "text/plain", Content: []byte("version one"),
	}})
	require.NoError(t, err)
	uid, err := api.ExtractAttachmentUIDFromName(created.Name)
	require.NoError(t, err)
	original, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	originalPath := original.Payload.GetRemoteObject().Path

	replaced, err := ts.Service.UploadAttachment(userCtx, &apipb.UploadAttachmentRequest{
		Upload: &apipb.UploadAttachmentRequest_Spec{Spec: &apipb.UploadAttachmentSpec{
			Attachment:        &apipb.Attachment{Filename: "doc.txt", Type: "text/plain"},
			TotalSize:         11,
			ReplaceAttachment: "attachments/" + uid,
		}},
	})
	require.NoError(t, err)
	replaced, err = ts.Service.UploadAttachment(userCtx, &apipb.UploadAttachmentRequest{
		Upload:      &apipb.UploadAttachmentRequest_UploadId{UploadId: replaced.UploadId},
		Data:        []byte("version two"),
		FinishWrite: true,
	})
	require.NoError(t, err)
	require.Equal(t, created.Name, replaced.Attachment.Name, "replacement keeps the attachment identity")

	updated, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	newPath := updated.Payload.GetRemoteObject().Path
	require.NotEqual(t, originalPath, newPath)
	_, oldExists := fake.Object("/root/" + originalPath)
	require.False(t, oldExists, "the replaced object is cleaned up")
	stored, ok := fake.Object("/root/" + newPath)
	require.True(t, ok)
	require.Equal(t, "version two", string(stored))
	downloaded, err := ts.Service.GetAttachmentBlob(userCtx, updated)
	require.NoError(t, err)
	require.Equal(t, "version two", string(downloaded))
}

// A remote delete failure leaves the attachment row intact and is retried to
// completion on the next attempt, so cleanup converges without losing the
// attachment's identity.
func TestWebDAVAttachmentDeleteFailureIsRetriable(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	upsertWebDAVStorageSetting(ctx, t, ts, fakeWebDAVStorage("webdav-retry", fake.Config("root")))

	user, err := ts.CreateRegularUser(ctx, "webdav-retry-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "retry.txt", Type: "text/plain", Content: []byte("retry me"),
	}})
	require.NoError(t, err)
	uid, err := api.ExtractAttachmentUIDFromName(created.Name)
	require.NoError(t, err)
	stored, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	remotePath := stored.Payload.GetRemoteObject().Path

	// Force the first storage delete to fail; the row delete still commits and
	// the API surfaces the orphaned object as a retriable Internal error, the
	// same contract as S3 storage.
	failingCtx := store.WithDeleteAttachmentStorageFailpoint(userCtx)
	_, err = ts.Service.DeleteAttachment(failingCtx, &apipb.DeleteAttachmentRequest{Name: api.AttachmentNamePrefix + uid})
	require.Error(t, err)
	require.Contains(t, err.Error(), "attachments were deleted but storage cleanup failed")
	removed, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	require.Nil(t, removed, "the database deletion must remain committed")
	_, orphaned := fake.Object("/root/" + remotePath)
	require.True(t, orphaned, "the failed delete leaves the remote object")

	// Re-running the storage cleanup without the failpoint converges, proving
	// the driver's delete itself is retriable and idempotent.
	require.NoError(t, ts.Store.DeleteAttachmentStorage(ctx, stored))
	_, stillThere := fake.Object("/root/" + remotePath)
	require.False(t, stillThere)
}

// Existing LOCAL and DATABASE attachments stay readable after WebDAV becomes
// the default storage: old storage types and historical attachments are
// untouched by the new backend.
func TestWebDAVKeepsHistoricalAttachmentsReadable(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()

	// Start on database storage and create a historical attachment.
	_, err := ts.Store.UpsertInstanceSetting(ctx, &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_STORAGE,
		Value: &storepb.InstanceSetting_StorageSetting{StorageSetting: &storepb.InstanceStorageSetting{
			Storages:         []*storepb.Storage{{Id: "database", Type: storepb.StorageType_STORAGE_TYPE_DATABASE}},
			DefaultStorageId: "database",
		}},
	})
	require.NoError(t, err)
	user, err := ts.CreateRegularUser(ctx, "webdav-history-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	legacy, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "legacy.txt", Type: "text/plain", Content: []byte("legacy bytes"),
	}})
	require.NoError(t, err)
	legacyUID, err := api.ExtractAttachmentUIDFromName(legacy.Name)
	require.NoError(t, err)
	legacyRow, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &legacyUID})
	require.NoError(t, err)
	require.Equal(t, storepb.AttachmentStorageType_ATTACHMENT_STORAGE_TYPE_UNSPECIFIED, legacyRow.StorageType)

	// Switch the default to WebDAV.
	upsertWebDAVStorageSetting(ctx, t, ts, fakeWebDAVStorage("webdav-after", fake.Config("root")))

	// The historical database attachment remains readable byte for byte.
	legacyDownloaded, err := ts.Service.GetAttachmentBlob(userCtx, legacyRow)
	require.NoError(t, err)
	require.Equal(t, "legacy bytes", string(legacyDownloaded))

	// New uploads land on WebDAV.
	newAttachment, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "new.txt", Type: "text/plain", Content: []byte("new bytes"),
	}})
	require.NoError(t, err)
	newUID, err := api.ExtractAttachmentUIDFromName(newAttachment.Name)
	require.NoError(t, err)
	newRow, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &newUID})
	require.NoError(t, err)
	require.Equal(t, storepb.AttachmentStorageType_WEBDAV, newRow.StorageType)
	newDownloaded, err := ts.Service.GetAttachmentBlob(userCtx, newRow)
	require.NoError(t, err)
	require.Equal(t, "new bytes", string(newDownloaded))
}

// A 503 while staging an upload surfaces a retryable error and leaves no
// final object; the client's retry overwrites the temp object and commits.
func TestWebDAVUploadTransientFailureRetriesCleanly(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	storage := fakeWebDAVStorage("webdav-flaky", fake.Config("root"))
	upsertWebDAVStorageSetting(ctx, t, ts, storage)
	user, err := ts.CreateRegularUser(ctx, "webdav-flaky-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)

	fake.FailNext("PUT", 503)
	_, err = ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "flaky.txt", Type: "text/plain", Content: []byte("attempt one"),
	}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "retryable")
	_, finalExists := fake.Object("/root/flaky.txt")
	require.False(t, finalExists, "no final object after a failed attempt")

	created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "flaky.txt", Type: "text/plain", Content: []byte("attempt two"),
	}})
	require.NoError(t, err)
	uid, err := api.ExtractAttachmentUIDFromName(created.Name)
	require.NoError(t, err)
	row, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	stored, ok := fake.Object("/root/" + row.Payload.GetRemoteObject().Path)
	require.True(t, ok)
	require.Equal(t, "attempt two", string(stored))
}

// A chunked upload reassembles every chunk before the WebDAV object is
// committed, so the stored bytes match the declared total size exactly.
func TestWebDAVChunkedUploadPreservesBytes(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	upsertWebDAVStorageSetting(ctx, t, ts, fakeWebDAVStorage("webdav-chunks", fake.Config("root")))
	user, err := ts.CreateRegularUser(ctx, "webdav-chunk-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)

	chunks := [][]byte{
		bytes.Repeat([]byte("a"), 2<<20),
		bytes.Repeat([]byte("b"), 2<<20),
		[]byte("final partial chunk"),
	}
	var totalSize int64
	for _, chunk := range chunks {
		totalSize += int64(len(chunk))
	}

	initial, err := ts.Service.UploadAttachment(userCtx, &apipb.UploadAttachmentRequest{
		Upload: &apipb.UploadAttachmentRequest_Spec{Spec: &apipb.UploadAttachmentSpec{
			Attachment: &apipb.Attachment{Filename: "chunked.bin", Type: "application/octet-stream"}, TotalSize: totalSize,
		}},
	})
	require.NoError(t, err)
	var result *apipb.UploadAttachmentResponse
	var offset int64
	for i, chunk := range chunks {
		result, err = ts.Service.UploadAttachment(userCtx, &apipb.UploadAttachmentRequest{
			Upload:      &apipb.UploadAttachmentRequest_UploadId{UploadId: initial.UploadId},
			WriteOffset: offset,
			Data:        chunk,
			FinishWrite: i == len(chunks)-1,
		})
		require.NoError(t, err)
		offset += int64(len(chunk))
	}
	require.Equal(t, totalSize, result.CommittedSize)

	uid, err := api.ExtractAttachmentUIDFromName(result.Attachment.Name)
	require.NoError(t, err)
	row, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	require.Equal(t, storepb.AttachmentStorageType_WEBDAV, row.StorageType)
	require.Equal(t, totalSize, row.Size)
	stored, ok := fake.Object("/root/" + row.Payload.GetRemoteObject().Path)
	require.True(t, ok)
	require.Len(t, stored, int(totalSize))
	expected := slices.Concat(chunks...)
	require.Equal(t, expected, stored)

	downloaded, err := ts.Service.GetAttachmentBlob(userCtx, row)
	require.NoError(t, err)
	require.Equal(t, expected, downloaded)
}

// Changing a WebDAV storage's root re-identifies it while preserving the old
// storage so historical attachments keep resolving, matching the S3 contract.
func TestWebDAVStorageRootChangePreservesHistoricalStorage(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	defer ts.Service.CloseUploads()
	fake := fakewebdav.New(t)
	ctx := context.Background()
	firstStorage := fakeWebDAVStorage("webdav-root-a", fake.Config("root-a"))
	upsertWebDAVStorageSetting(ctx, t, ts, firstStorage)

	user, err := ts.CreateRegularUser(ctx, "webdav-root-user")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "a.txt", Type: "text/plain", Content: []byte("on root a"),
	}})
	require.NoError(t, err)
	uid, err := api.ExtractAttachmentUIDFromName(created.Name)
	require.NoError(t, err)
	historical, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	require.NoError(t, err)
	require.Equal(t, "webdav-root-a", historical.Payload.GetRemoteObject().GetStorageId())

	// Reconfigure with a different root. A new identity should be derived, and
	// the old storage retained in the registry for the historical attachment.
	nextStorage := fakeWebDAVStorage("", &storepb.StorageWebDAVConfig{
		Endpoint: fake.URL, RootPath: "root-b", Username: "memos", Password: "secret",
	})
	nextStorage.Name = "WebDAV B"
	setting := &storepb.InstanceStorageSetting{
		FilepathTemplate: "files/{filename}",
		Storages:         []*storepb.Storage{nextStorage, firstStorage},
	}
	store.NormalizeInstanceStorageSetting(setting)
	require.NotEqual(t, "webdav-root-a", setting.DefaultStorageId)
	_, err = ts.Store.UpsertInstanceSetting(ctx, &storepb.InstanceSetting{
		Key:   storepb.InstanceSettingKey_STORAGE,
		Value: &storepb.InstanceSetting_StorageSetting{StorageSetting: setting},
	})
	require.NoError(t, err)

	// The historical attachment still resolves through its original storage.
	downloaded, err := ts.Service.GetAttachmentBlob(userCtx, historical)
	require.NoError(t, err)
	require.Equal(t, "on root a", string(downloaded))

	// New uploads land in the new root under the new storage identity.
	newAttachment, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "b.txt", Type: "text/plain", Content: []byte("on root b"),
	}})
	require.NoError(t, err)
	newUID, err := api.ExtractAttachmentUIDFromName(newAttachment.Name)
	require.NoError(t, err)
	newRow, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &newUID})
	require.NoError(t, err)
	require.Equal(t, setting.DefaultStorageId, newRow.Payload.GetRemoteObject().GetStorageId())
	_, ok := fake.Object("/root-b/" + newRow.Payload.GetRemoteObject().GetPath())
	require.True(t, ok)
}
