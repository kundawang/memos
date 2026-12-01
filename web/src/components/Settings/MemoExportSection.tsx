import { timestampDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { Button, Field, Fieldset, Radio, RadioGroup } from "@usememos/ui";
import dayjs from "dayjs";
import { DownloadIcon, UploadIcon } from "lucide-react";
import { useRef, useState } from "react";
import useCurrentUser from "@/hooks/useCurrentUser";
import { getErrorMessage, hasErrorReason } from "@/lib/error";
import { importStagedMemos, refreshStagedMemoImportPlan, type StagedMemoImport, stageMemoImport } from "@/lib/memo-export";
import { showErrorToast, toast } from "@/lib/toast";
import type { ImportMemosIssue, ImportMemosReport } from "@/types/proto/api/user_service_pb";
import { ImportMemosRequest_ConflictPolicy, User_Role } from "@/types/proto/api/user_service_pb";
import { useTranslate } from "@/utils/i18n";
import SettingGroup from "./SettingGroup";
import { SettingList, SettingListItem, StatRow } from "./SettingList";
import SettingSection from "./SettingSection";
import { useExportMemos } from "./useExportMemos";

const POLICIES = [
  {
    value: ImportMemosRequest_ConflictPolicy.SKIP,
    label: "setting.memo-export.policy-skip",
    description: "setting.memo-export.policy-skip-description",
  },
  {
    value: ImportMemosRequest_ConflictPolicy.REPLACE,
    label: "setting.memo-export.policy-replace",
    description: "setting.memo-export.policy-replace-description",
  },
  {
    value: ImportMemosRequest_ConflictPolicy.DUPLICATE,
    label: "setting.memo-export.policy-duplicate",
    description: "setting.memo-export.policy-duplicate-description",
  },
] as const;

// ErrorInfo reason the server attaches when a token-bearing plan's premises
// changed after preview (archive, user, policy, or related memo versions).
const STALE_PLAN_REASON = "MEMO_IMPORT_PLAN_STALE";

// The import walks through three stages: pick a file, review what the server
// says the archive would do, then read the report. The conflict policy is only
// asked for in the review stage, and only when some memos already exist.
type ImportStage =
  | { kind: "idle" }
  | { kind: "review"; file: File; staged: StagedMemoImport; policy: ImportMemosRequest_ConflictPolicy }
  | { kind: "done"; report: ImportMemosReport };

const IssueList = ({ issues, tone }: { issues: ImportMemosIssue[]; tone: "warning" | "failure" }) => {
  if (issues.length === 0) return null;
  return (
    <ul className={`flex flex-col gap-1 mu-caption ${tone === "failure" ? "text-mu-danger" : "text-mu-text-secondary"}`}>
      {issues.map((issue, index) => (
        <li key={`${tone}-${index}`}>{issue.memoUid ? `${issue.memoUid}: ${issue.message}` : issue.message}</li>
      ))}
    </ul>
  );
};

const MemoExportSection = () => {
  const t = useTranslate();
  const user = useCurrentUser();
  const fileInputRef = useRef<HTMLInputElement>(null);
  const { exportMemos, exporting } = useExportMemos();
  const [busy, setBusy] = useState(false);
  // planRefreshing is true while a policy change re-requests the plan so the
  // confirmation token stays bound to the policy the reviewer selects.
  const [planRefreshing, setPlanRefreshing] = useState(false);
  const [stage, setStage] = useState<ImportStage>({ kind: "idle" });
  const isAdmin = user?.role === User_Role.ADMIN;

  const handleFileChosen = async (event: React.ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file || !user) return;
    setBusy(true);
    try {
      // The review starts on the SKIP policy, which is also the token's
      // bound policy for the first plan.
      const staged = await stageMemoImport(user.name, file, ImportMemosRequest_ConflictPolicy.SKIP);
      setStage({ kind: "review", file, staged, policy: ImportMemosRequest_ConflictPolicy.SKIP });
    } catch (error) {
      showErrorToast(getErrorMessage(error, t("setting.memo-export.import-failed")));
    } finally {
      setBusy(false);
    }
  };

  // handlePolicyChange re-plans on the same staged archive so the returned
  // confirmation token binds the newly chosen conflict policy.
  const handlePolicyChange = async (value: ImportMemosRequest_ConflictPolicy) => {
    if (stage.kind !== "review" || !user || planRefreshing) return;
    const review = stage;
    setStage({ ...review, policy: value });
    setPlanRefreshing(true);
    try {
      const plan = await refreshStagedMemoImportPlan(user.name, review.staged, value);
      setStage((current) => (current.kind === "review" ? { ...current, policy: value, staged: { ...current.staged, plan } } : current));
    } catch (error) {
      showErrorToast(getErrorMessage(error, t("setting.memo-export.import-failed")));
      if (ConnectError.from(error).code === Code.NotFound) {
        // The staged upload expired; start over from the file picker.
        setStage({ kind: "idle" });
      }
    } finally {
      setPlanRefreshing(false);
    }
  };

  const handleImport = async () => {
    if (stage.kind !== "review" || !user) return;
    const review = stage;
    setBusy(true);
    try {
      const report = await importStagedMemos(user.name, review.staged, review.policy);
      setStage({ kind: "done", report });
      toast.add({ title: t("setting.memo-export.import-success", { created: report.created, updated: report.updated }), type: "success" });
    } catch (error) {
      showErrorToast(getErrorMessage(error, t("setting.memo-export.import-failed")));
      if (ConnectError.from(error).code === Code.NotFound) {
        // The staged upload expired; start over from the file picker.
        setStage({ kind: "idle" });
      } else if (hasErrorReason(error, STALE_PLAN_REASON)) {
        // The confirmed plan drifted after preview. Fetch a fresh plan and
        // token for the chosen policy so the reviewer can confirm again.
        try {
          const plan = await refreshStagedMemoImportPlan(user.name, review.staged, review.policy);
          setStage((current) => (current.kind === "review" ? { ...current, staged: { ...current.staged, plan } } : current));
        } catch (refreshError) {
          if (ConnectError.from(refreshError).code === Code.NotFound) {
            setStage({ kind: "idle" });
          }
        }
      }
    } finally {
      setBusy(false);
    }
  };

  if (!user) return null;

  return (
    <SettingSection title={t("setting.memo-export.label")} description={t("setting.memo-export.description")}>
      <SettingGroup
        title={t("setting.memo-export.export-title")}
        description={isAdmin ? t("setting.memo-export.export-description") : t("setting.memo-export.export-admin-only")}
      >
        {isAdmin && (
          <SettingList>
            <SettingListItem label={t("setting.memo-export.export-label")} description={t("setting.memo-export.export-detail")}>
              <Button variant="neutral" disabled={exporting} onClick={() => exportMemos(user.username)} icon={<DownloadIcon />}>
                {exporting ? t("setting.memo-export.exporting") : t("setting.memo-export.export-action")}
              </Button>
            </SettingListItem>
          </SettingList>
        )}
      </SettingGroup>

      <SettingGroup showSeparator title={t("setting.memo-export.import-title")} description={t("setting.memo-export.import-description")}>
        <input
          ref={fileInputRef}
          type="file"
          accept=".zip,application/zip,application/vnd.usememos.export+zip,application/vnd.usememos.archive+zip"
          className="hidden"
          onChange={handleFileChosen}
        />

        {stage.kind === "idle" && (
          <SettingList>
            <SettingListItem label={t("setting.memo-export.import-label")} description={t("setting.memo-export.import-detail")}>
              <Button variant="neutral" disabled={busy} onClick={() => fileInputRef.current?.click()} icon={<UploadIcon />}>
                {busy ? t("setting.memo-export.reading") : t("setting.memo-export.import-action")}
              </Button>
            </SettingListItem>
          </SettingList>
        )}

        {stage.kind === "review" && (
          <div className="flex flex-col gap-3">
            <SettingList>
              <StatRow label={t("setting.memo-export.review-file")} value={stage.file.name} />
              <StatRow
                label={t("setting.memo-export.review-exported")}
                value={`${stage.staged.plan.exporter} · ${
                  stage.staged.plan.exportTime ? dayjs(timestampDate(stage.staged.plan.exportTime)).format("YYYY-MM-DD HH:mm") : ""
                }`}
              />
              <StatRow label={t("setting.memo-export.review-memos")} value={String(stage.staged.plan.memoCount)} />
              <StatRow label={t("setting.memo-export.review-attachments")} value={String(stage.staged.plan.attachmentCount)} />
              <StatRow label={t("setting.memo-export.review-new")} value={String(stage.staged.plan.new + stage.staged.plan.renamed)} />
              <StatRow label={t("setting.memo-export.review-existing")} value={String(stage.staged.plan.existing)} />
            </SettingList>

            {stage.staged.plan.existing > 0 && (
              <Field.Root>
                <Fieldset.Root
                  render={
                    <RadioGroup
                      value={String(stage.policy)}
                      disabled={planRefreshing}
                      onValueChange={(value) => void handlePolicyChange(Number(value) as ImportMemosRequest_ConflictPolicy)}
                    />
                  }
                >
                  <Fieldset.Legend>{t("setting.memo-export.policy-question", { count: stage.staged.plan.existing })}</Fieldset.Legend>
                  {POLICIES.map((option) => (
                    <Field.Item key={option.value}>
                      <Field.Label className="items-start">
                        <Radio value={String(option.value)} className="mt-0.5" />
                        <span className="flex flex-col gap-1 leading-5">
                          <span className="mu-body text-mu-text">{t(option.label)}</span>
                          <span className="mu-caption text-mu-text-secondary">{t(option.description)}</span>
                        </span>
                      </Field.Label>
                    </Field.Item>
                  ))}
                </Fieldset.Root>
              </Field.Root>
            )}

            <IssueList issues={stage.staged.plan.warnings} tone="warning" />

            <div className="flex items-center justify-end gap-2">
              <Button variant="ghost" disabled={busy} onClick={() => setStage({ kind: "idle" })}>
                {t("common.cancel")}
              </Button>
              <Button variant="primary" disabled={busy || planRefreshing} onClick={handleImport}>
                {busy
                  ? t("setting.memo-export.importing")
                  : planRefreshing
                    ? t("setting.memo-export.reading")
                    : t("setting.memo-export.import-confirm", { count: stage.staged.plan.memoCount })}
              </Button>
            </div>
          </div>
        )}

        {stage.kind === "done" && (
          <div className="flex flex-col gap-3">
            <SettingList>
              <StatRow label={t("setting.memo-export.report-created")} value={String(stage.report.created)} />
              <StatRow label={t("setting.memo-export.report-updated")} value={String(stage.report.updated)} />
              <StatRow label={t("setting.memo-export.report-skipped")} value={String(stage.report.skipped)} />
              <StatRow label={t("setting.memo-export.report-failed")} value={String(stage.report.failed)} />
            </SettingList>
            <IssueList issues={stage.report.failures} tone="failure" />
            <IssueList issues={stage.report.warnings} tone="warning" />
            <div className="flex items-center justify-end">
              <Button variant="neutral" onClick={() => setStage({ kind: "idle" })}>
                {t("setting.memo-export.import-another")}
              </Button>
            </div>
          </div>
        )}
      </SettingGroup>
    </SettingSection>
  );
};

export default MemoExportSection;
