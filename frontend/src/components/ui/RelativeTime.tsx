import { useI18n } from "../../i18n";
import { absoluteTime, relativeTime } from "../../lib/format";

/** "2h ago", with the absolute timestamp on hover / focus. */
export function RelativeTime({ at }: { at: number }) {
  // Subscribe to i18n context so language toggles immediately re-format timestamps.
  useI18n();
  const date = new Date(at * 1000);
  if (!Number.isFinite(at) || Number.isNaN(date.getTime())) {
    return <span className="muted">—</span>;
  }
  const abs = absoluteTime(at);
  return (
    <time
      className="reltime num"
      dateTime={date.toISOString()}
      data-tip={abs}
      aria-label={abs}
      tabIndex={0}
    >
      {relativeTime(at)}
    </time>
  );
}
