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
  onRetry: () => void;
}) {
  const [asked, setAsked] = useState(false);
  if (!message && !asked) return null;
  return (
    <div className="notice notice-warn">
      <p role={alert ? "alert" : undefined}>{message ?? checkedText}</p>
      <button
        type="button"
        aria-disabled={checking}
        onClick={() => {
          if (checking) return;
          setAsked(true);
          onRetry();
        }}
      >
        {checking ? checkingText : retry}
      </button>
      <span className="sr-only" role="status">
        {checking ? checkingText : asked && !alert ? (message ?? checkedText) : ""}
      </span>
    </div>
  );
}
