package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

func webdavStorageSetting(endpoint, root string) *storepb.InstanceStorageSetting {
	return &storepb.InstanceStorageSetting{
		Storages: []*storepb.Storage{{
			Name: "WebDAV",
			Type: storepb.StorageType_STORAGE_TYPE_WEBDAV,
			Config: &storepb.Storage_WebdavConfig{WebdavConfig: &storepb.StorageWebDAVConfig{
				Endpoint: endpoint,
				RootPath: root,
				Username: "memos",
				Password: "stored-password",
			}},
		}},
	}
}

func TestNormalizeInstanceStorageSettingAssignsWebDAVIdentity(t *testing.T) {
	setting := webdavStorageSetting("https://dav.example.com", "memos/attachments")
	store.NormalizeInstanceStorageSetting(setting)

	require.Len(t, setting.Storages, 1, "a configured WebDAV registry must not gain a LOCAL fallback")
	configured := store.GetDefaultStorage(setting)
	require.NotNil(t, configured)
	require.Equal(t, storepb.StorageType_STORAGE_TYPE_WEBDAV, configured.Type)
	require.NotEmpty(t, configured.Id)
	require.Contains(t, configured.Id, "webdav-")
	require.Equal(t, configured.Id, setting.DefaultStorageId)
}

func TestWebDAVIdentityStableAcrossCredentialAndSlashChanges(t *testing.T) {
	first := webdavStorageSetting("https://dav.example.com", "memos/attachments")
	store.NormalizeInstanceStorageSetting(first)

	second := webdavStorageSetting("https://dav.example.com/", "/memos/attachments/")
	second.Storages[0].GetWebdavConfig().Password = "rotated-password"
	store.NormalizeInstanceStorageSetting(second)

	require.Equal(t, first.DefaultStorageId, second.DefaultStorageId,
		"credential rotation and slash normalization must not change storage identity")
	require.True(t, store.StorageNamespaceEqual(first.Storages[0], second.Storages[0]))
}

func TestWebDAVNamespaceChangesOnRootOrEndpoint(t *testing.T) {
	base := webdavStorageSetting("https://dav.example.com", "memos/attachments")
	store.NormalizeInstanceStorageSetting(base)

	otherRoot := webdavStorageSetting("https://dav.example.com", "memos/other")
	store.NormalizeInstanceStorageSetting(otherRoot)
	require.NotEqual(t, base.DefaultStorageId, otherRoot.DefaultStorageId)
	require.False(t, store.StorageNamespaceEqual(base.Storages[0], otherRoot.Storages[0]))

	otherEndpoint := webdavStorageSetting("https://dav2.example.com", "memos/attachments")
	store.NormalizeInstanceStorageSetting(otherEndpoint)
	require.NotEqual(t, base.DefaultStorageId, otherEndpoint.DefaultStorageId)
}

func TestPrepareWebDAVUpdatePreservesEmptyPassword(t *testing.T) {
	existing := webdavStorageSetting("https://dav.example.com", "root")
	store.NormalizeInstanceStorageSetting(existing)
	existingID := existing.DefaultStorageId

	incoming := webdavStorageSetting("https://dav.example.com", "root")
	incoming.Storages[0].Id = existingID
	incoming.Storages[0].GetWebdavConfig().Password = ""
	incoming.DefaultStorageId = existingID
	require.NoError(t, store.PrepareInstanceStorageSettingUpdate(incoming, existing))
	require.Equal(t, "stored-password", store.FindStorage(incoming, existingID).GetWebdavConfig().Password)
}

func TestPrepareWebDAVUpdateAllowsAnonymousStorage(t *testing.T) {
	setting := &storepb.InstanceStorageSetting{
		Storages: []*storepb.Storage{{
			Name: "Anonymous WebDAV",
			Type: storepb.StorageType_STORAGE_TYPE_WEBDAV,
			Config: &storepb.Storage_WebdavConfig{WebdavConfig: &storepb.StorageWebDAVConfig{
				Endpoint: "https://dav.example.com",
				RootPath: "public",
			}},
		}},
	}
	store.NormalizeInstanceStorageSetting(setting)
	require.NoError(t, store.PrepareInstanceStorageSettingUpdate(setting, nil))
	require.NotEmpty(t, setting.DefaultStorageId)
	require.Empty(t, store.GetDefaultStorage(setting).GetWebdavConfig().Password)
}
func TestResolveWebDAVStorageByID(t *testing.T) {
	setting := webdavStorageSetting("https://dav.example.com", "root")
	store.NormalizeInstanceStorageSetting(setting)
	id := setting.DefaultStorageId

	resolved, err := store.ResolveStorage(setting, id, nil)
	require.NoError(t, err)
	require.Equal(t, storepb.StorageType_STORAGE_TYPE_WEBDAV, resolved.Type)
	require.Equal(t, "root", resolved.GetWebdavConfig().RootPath)

	_, err = store.ResolveStorage(setting, "missing-storage", nil)
	require.Error(t, err)
}

func TestNormalizeInstanceStorageSettingKeepsWebDAVAlongsideS3(t *testing.T) {
	webDAVSetting := webdavStorageSetting("https://dav.example.com", "root")
	store.NormalizeInstanceStorageSetting(webDAVSetting)
	require.Len(t, webDAVSetting.Storages, 1, "a WebDAV registry must not gain a LOCAL fallback")

	s3Storage := &storepb.Storage{
		Name: "bucket",
		Type: storepb.StorageType_STORAGE_TYPE_S3,
		Config: &storepb.Storage_S3Config{S3Config: &storepb.StorageS3Config{
			AccessKeyId:     "access-key",
			AccessKeySecret: "secret",
			Endpoint:        "https://s3.example.com",
			Region:          "us-east-1",
			Bucket:          "bucket",
		}},
	}

	combined := &storepb.InstanceStorageSetting{
		Storages:         append(webDAVSetting.Storages, s3Storage),
		DefaultStorageId: webDAVSetting.DefaultStorageId,
	}
	store.NormalizeInstanceStorageSetting(combined)
	require.Len(t, combined.Storages, 2)
	require.Equal(t, webDAVSetting.DefaultStorageId, combined.DefaultStorageId)
	require.Equal(t, storepb.StorageType_STORAGE_TYPE_WEBDAV, store.GetDefaultStorage(combined).Type)
}
