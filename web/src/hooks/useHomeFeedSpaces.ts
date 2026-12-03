import { create } from "@bufbuild/protobuf";
import { FieldMaskSchema } from "@bufbuild/protobuf/wkt";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo } from "react";
import { userServiceClient } from "@/connect";
import { memoKeys } from "@/hooks/useMemoQueries";
import { userKeys, useUserSettings } from "@/hooks/useUserQueries";
import { buildUserSettingName } from "@/lib/resource-names";
import { type UserSetting, UserSetting_Key, UserSettingSchema } from "@/types/proto/api/user_service_pb";

/**
 * Home feed Space exclusions: the Spaces the viewer has hidden from their
 * personal home feed. The value is derived from the user settings query so it
 * shares its cache and lifecycle with the rest of the account preferences.
 */
export function useHomeFeedSpaces(currentUserName?: string) {
  const { data, isLoading, isError } = useUserSettings(currentUserName);

  const excludedSpaceNames = useMemo(() => {
    const setting = data?.settings.find((item: UserSetting) => item.value.case === "homeFeedSpacesSetting");
    return setting?.value.case === "homeFeedSpacesSetting" ? setting.value.value.spaces : [];
  }, [data]);

  const excludedSpaceNameSet = useMemo(() => new Set(excludedSpaceNames), [excludedSpaceNames]);

  const queryClient = useQueryClient();

  const setHomeFeedSpaces = useMutation({
    mutationFn: async (spaces: string[]) => {
      if (!currentUserName) {
        throw new Error("No current user");
      }
      const userSetting = create(UserSettingSchema, {
        name: buildUserSettingName(currentUserName, UserSetting_Key.HOME_FEED_SPACES),
        value: {
          case: "homeFeedSpacesSetting",
          value: { spaces },
        },
      });
      return await userServiceClient.updateUserSetting({
        userSetting,
        updateMask: create(FieldMaskSchema, { paths: ["spaces"] }),
      });
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: [...userKeys.all, "settings"] });
      // Every memo list and the home count adopt the new exclusion at once.
      void queryClient.invalidateQueries({ queryKey: memoKeys.all });
      void queryClient.invalidateQueries({ queryKey: userKeys.stats() });
    },
  });

  const toggleSpace = useCallback(
    (spaceName: string, hidden: boolean) => {
      const next = hidden
        ? [...excludedSpaceNames.filter((name) => name !== spaceName), spaceName]
        : excludedSpaceNames.filter((name) => name !== spaceName);
      return setHomeFeedSpaces.mutateAsync(next);
    },
    [excludedSpaceNames, setHomeFeedSpaces],
  );

  return {
    excludedSpaceNames,
    excludedSpaceNameSet,
    isLoading,
    isError,
    isUpdating: setHomeFeedSpaces.isPending,
    setHomeFeedSpaces,
    toggleSpace,
  };
}
