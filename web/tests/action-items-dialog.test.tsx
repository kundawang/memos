import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import ActionItemsDialog from "@/components/MemoActionItems/ActionItemsDialog";
import type { Memo } from "@/types/proto/api/memo_service_pb";

const mocks = vi.hoisted(() => ({
  extract: vi.fn(),
  confirm: vi.fn(),
  onOpenChange: vi.fn(),
  toastAdd: vi.fn(),
  getErrorInfo: vi.fn(),
  getErrorMessage: vi.fn((error: unknown) => (error instanceof Error ? error.message : "action items failed")),
}));

vi.mock("@/connect", () => ({
  aiServiceClient: {
    extractActionItems: (request: unknown) => mocks.extract(request),
    confirmActionItems: (request: unknown) => mocks.confirm(request),
  },
}));

vi.mock("@/lib/toast", () => ({ toast: { add: mocks.toastAdd } }));

vi.mock("@/lib/error", () => ({
  getErrorInfo: (error: unknown) => mocks.getErrorInfo(error),
  getErrorMessage: (error: unknown, fallback?: string) => mocks.getErrorMessage(error) || fallback,
}));

vi.mock("@/hooks/useMemoQueries", () => ({
  memoKeys: { detail: (name: string) => ["memo", "detail", name], all: ["memo"] },
}));

vi.mock("@/utils/i18n", () => ({
  useTranslate: () => (key: string) => key,
  translate: (key: string) => key,
}));

const memo = { name: "memos/meeting-notes", content: "周三先备份，再通知用户。" } as Memo;

const previewResponse = {
  version: "ai-action-v1-fingerprint",
  truncated: false,
  candidates: [
    { text: "周三先完成备份", sourceSnippet: "周三先完成数据库备份" },
    { text: "备份后通知用户", sourceSnippet: "再通知全体用户维护窗口" },
  ],
};

function renderDialog() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const utils = render(
    <QueryClientProvider client={queryClient}>
      <ActionItemsDialog open onOpenChange={mocks.onOpenChange} memo={memo} />
    </QueryClientProvider>,
  );
  return { ...utils, queryClient };
}

describe("ActionItemsDialog", () => {
  beforeEach(() => {
    mocks.extract.mockReset().mockResolvedValue(previewResponse);
    mocks.confirm.mockReset().mockResolvedValue({
      appendedCount: 2,
      memo: { name: memo.name, content: "original\n\n## Action items\n\n- [ ] 周三先完成备份\n- [ ] 备份后通知用户\n" },
    });
    mocks.onOpenChange.mockClear();
    mocks.toastAdd.mockClear();
    mocks.getErrorInfo.mockReset().mockReturnValue(undefined);
    mocks.getErrorMessage.mockReset().mockImplementation((error: unknown) => (error instanceof Error ? error.message : "failed"));
  });

  it("previews recorded candidates with snippets and confirms the selected checklist", async () => {
    const { queryClient } = renderDialog();

    // Loading state is replaced by the candidate list once the recorded reply arrives.
    expect(await screen.findByText("action-items.title")).toBeInTheDocument();
    expect(await screen.findByText("周三先完成备份")).toBeInTheDocument();
    expect(screen.getByText("周三先完成数据库备份")).toBeInTheDocument();
    expect(screen.getByText("备份后通知用户")).toBeInTheDocument();
    // All candidates are selected by default; the confirm button carries the count key.
    const confirmButton = screen.getByRole("button", { name: "action-items.confirm" });
    expect(confirmButton).toBeEnabled();

    fireEvent.click(confirmButton);

    await waitFor(() => {
      expect(mocks.confirm).toHaveBeenCalledTimes(1);
    });
    expect(mocks.confirm).toHaveBeenCalledWith({
      memo: "memos/meeting-notes",
      version: "ai-action-v1-fingerprint",
      items: [{ text: "周三先完成备份" }, { text: "备份后通知用户" }],
    });
    // The updated memo lands in the detail cache, a success toast fires, and the dialog closes.
    expect(queryClient.getQueryData(["memo", "detail", memo.name])).toMatchObject({ name: memo.name });
    expect(mocks.toastAdd).toHaveBeenCalledWith(expect.objectContaining({ type: "success" }));
    expect(mocks.onOpenChange).toHaveBeenCalledWith(false);
  });

  it("sends only the texts the user keeps selected", async () => {
    renderDialog();
    await screen.findByText("周三先完成备份");

    // Uncheck the first candidate via its row checkbox (aria-label is the candidate text).
    fireEvent.click(screen.getByRole("checkbox", { name: "周三先完成备份" }));
    fireEvent.click(screen.getByRole("button", { name: "action-items.confirm" }));

    await waitFor(() => expect(mocks.confirm).toHaveBeenCalledTimes(1));
    expect(mocks.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        items: [{ text: "备份后通知用户" }],
      }),
    );
  });

  it("shows a diagnosable bad-JSON panel with the raw excerpt and retries on demand", async () => {
    mocks.extract.mockReset().mockRejectedValueOnce(new Error("provider replied with prose")).mockResolvedValueOnce(previewResponse);
    mocks.getErrorInfo.mockReturnValue({
      reason: "AI_ACTION_ITEMS_BAD_JSON",
      domain: "memos.api",
      metadata: { issue: "bad_json", raw_excerpt: "I cannot extract items from this." },
    });

    renderDialog();

    expect(await screen.findByText("action-items.error-bad-json-title")).toBeInTheDocument();
    expect(screen.getByText("I cannot extract items from this.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "action-items.confirm" })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "action-items.retry" }));
    expect(await screen.findByText("周三先完成备份")).toBeInTheDocument();
    expect(mocks.extract).toHaveBeenCalledTimes(2);
  });

  it("turns a confirm conflict into a re-extract flow instead of closing", async () => {
    mocks.confirm.mockReset().mockRejectedValue(new Error("memo changed"));
    mocks.getErrorInfo.mockImplementation((error: unknown) =>
      error instanceof Error && error.message === "memo changed"
        ? { reason: "ACTION_ITEMS_MEMO_CHANGED", domain: "memos.api", metadata: { issue: "version_changed" } }
        : undefined,
    );

    renderDialog();
    await screen.findByText("周三先完成备份");
    fireEvent.click(screen.getByRole("button", { name: "action-items.confirm" }));

    expect(await screen.findByText("action-items.conflict-title")).toBeInTheDocument();
    expect(mocks.onOpenChange).not.toHaveBeenCalledWith(false);

    // Re-extraction runs the preview again and returns to the selectable state.
    fireEvent.click(screen.getByRole("button", { name: "action-items.re-extract" }));
    expect(await screen.findByText("action-items.confirm")).toBeInTheDocument();
    expect(mocks.extract).toHaveBeenCalledTimes(2);
  });
});
