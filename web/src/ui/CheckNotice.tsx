import { useState } from "react";

export function CheckNotice({
  message,
  alert = false,
  checking,
  retry,
  checkingText,
  checkedText,
  onRetry,
}: {
  message: string | null;
  alert?: boolean;
  checking: boolean;
  retry: string;
  checkingText: string;
  checkedText: string;
  onRetry: () => Promise<unknown>;
}) {
  const [asked, setAsked] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const busy = checking || retrying;
  if (!message && !asked) return null;
  return (
    <div className="notice notice-warn">
      <p role={alert && !asked ? "alert" : undefined}>{message ?? checkedText}</p>
      <button
        type="button"
        aria-disabled={busy}
        onClick={() => {
          if (busy) return;
          setAsked(true);
          setRetrying(true);
          void onRetry().finally(() => setRetrying(false));
        }}
      >
        {busy ? checkingText : retry}
      </button>
      <span className="sr-only" role="status">
        {busy ? checkingText : asked ? (message ?? checkedText) : ""}
      </span>
    </div>
  );
}
