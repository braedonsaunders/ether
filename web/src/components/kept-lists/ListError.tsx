import { ApiError } from "../../lib/api";
import { keptListRefusal } from "../../lib/keptLists";
import { ErrorPanel } from "../feedback";
import { KeepSwitchLink } from "../keep/KeepCard";

/** What went wrong with a list, in the words for lists where there are any. */
export function ListError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const refusal = keptListRefusal(error);
  return (
    <>
      <ErrorPanel
        error={refusal ? new Error(refusal) : error}
        messageAsTitle={!!refusal}
        onRetry={onRetry}
      />
      {error instanceof ApiError && error.code === "keep_off" ? <KeepSwitchLink /> : null}
    </>
  );
}
