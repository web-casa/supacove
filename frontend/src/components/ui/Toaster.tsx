import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { CircleAlert, CircleCheck } from "lucide-react";
import { ToastContext, type PushToast } from "../../lib/toast";
import type { Tone } from "../../lib/status";

interface Toast {
  id: number;
  tone: Tone;
  text: string;
}

const LIFETIME_MS = 4500;

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toasts, setToasts] = useState<Toast[]>([]);
  const nextId = useRef(1);
  const timers = useRef<Set<number>>(new Set());

  useEffect(() => {
    const active = timers.current;
    return () => {
      for (const timer of active) window.clearTimeout(timer);
      active.clear();
    };
  }, []);

  const push = useCallback<PushToast>((tone, text) => {
    const id = nextId.current++;
    setToasts((cur) => [...cur.slice(-2), { id, tone, text }]);
    const timer = window.setTimeout(() => {
      timers.current.delete(timer);
      setToasts((cur) => cur.filter((t) => t.id !== id));
    }, LIFETIME_MS);
    timers.current.add(timer);
  }, []);

  return (
    <ToastContext.Provider value={push}>
      {children}
      <div className="toasts" role="status" aria-live="polite">
        {toasts.map((t) => (
          <div className={`toast tone-${t.tone}`} key={t.id}>
            {t.tone === "danger" ? (
              <CircleAlert size={15} aria-hidden />
            ) : (
              <CircleCheck size={15} aria-hidden />
            )}
            {t.text}
          </div>
        ))}
      </div>
    </ToastContext.Provider>
  );
}
