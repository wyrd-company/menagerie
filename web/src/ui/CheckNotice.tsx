import { useState } from "react";

export function CheckNotice({
  message,
  checking,
  retry,
  checkingText,
  checkedText,
  onRetry,
}: {
  message: string | null;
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
      <p>{message ?? checkedText}</p>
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
        {checking ? checkingText : asked ? (message ?? checkedText) : ""}
      </span>
    </div>
  );
}
