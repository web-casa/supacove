import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useLayoutEffect, useRef } from "react";
import {
  Bell,
  HardDriveUpload,
  History,
  LayoutDashboard,
  LogOut,
  type LucideIcon,
} from "lucide-react";
import { api, type User } from "../api/client";
import { useI18n } from "../i18n";
import { errorMessage } from "../lib/format";
import { useToast } from "../lib/toast";
import { useHashView, type View } from "../lib/useHashView";
import { Brand } from "./Brand";
import { DeliveryLog } from "./DeliveryLog";
import { DestinationsPanel } from "./DestinationsPanel";
import { UploadTargetsPanel } from "./UploadTargetsPanel";
import { HealthSummary } from "./HealthSummary";
import { PipelinePanel } from "./PipelinePanel";
import { ProtectionPanel } from "./ProtectionPanel";
import { RecentBackups } from "./RecentBackups";
import { VerifyTargetsPanel } from "./VerifyTargetsPanel";
import { WebhooksPanel } from "./WebhooksPanel";
import { Button } from "./ui/Button";
import { LangSwitch } from "./ui/LangSwitch";

const NAV: { view: View; key: string; icon: LucideIcon }[] = [
  { view: "overview", key: "nav.overview", icon: LayoutDashboard },
  { view: "backups", key: "nav.backups", icon: History },
  { view: "storage", key: "nav.storage", icon: HardDriveUpload },
  { view: "notifications", key: "nav.notifications", icon: Bell },
];

export function Dashboard({ user }: { user: User }) {
  const qc = useQueryClient();
  const toast = useToast();
  const { lang, t } = useI18n();
  const [view, setView] = useHashView();
  const navRef = useRef<HTMLElement>(null);
  const prevLang = useRef(lang);

  // Refresh server-localized copy (remediation, pooling warnings) when the UI
  // language switches so the active view matches the new Accept-Language.
  useEffect(() => {
    if (prevLang.current === lang) return;
    prevLang.current = lang;
    qc.invalidateQueries({ queryKey: ["tasks"] });
    qc.invalidateQueries({ queryKey: ["databases"] });
    qc.invalidateQueries({ queryKey: ["overview"] });
  }, [lang, qc]);

  // Slide the active-pill under the current nav item (and keep it there when
  // fonts load, language changes or the bar reflows).
  useLayoutEffect(() => {
    const nav = navRef.current;
    if (!nav) return;
    const place = () => {
      const el = nav.querySelector<HTMLElement>('[aria-current="page"]');
      if (!el) return;
      nav.style.setProperty("--pill-x", `${el.offsetLeft}px`);
      nav.style.setProperty("--pill-w", `${el.offsetWidth}px`);
    };
    place();
    const observer = new ResizeObserver(place);
    observer.observe(nav);
    for (const child of nav.children) observer.observe(child);
    return () => observer.disconnect();
  }, [view, lang]);
  const logout = useMutation({
    mutationFn: api.logout,
    onSuccess: async () => {
      // Cancel any in-flight ["me"] probe first so a delayed 200 cannot
      // resurrect the signed-out session, then drop ALL authenticated cache
      // immediately (review P1-11). Keep ["me"] = null and ["ready"] so App
      // switches straight to AuthScreen without a splash.
      await qc.cancelQueries({ queryKey: ["me"] });
      qc.setQueryData(["me"], null);
      qc.removeQueries({
        predicate: (q) => q.queryKey[0] !== "me" && q.queryKey[0] !== "ready",
      });
    },
    onError: (e) => {
      toast("danger", errorMessage(e));
    },
  });

  return (
    <div className="shell">
      <header className="topbar">
        <div className="topbar-inner">
          <Brand />
          <nav className="nav" aria-label={t("nav.sections")} ref={navRef}>
            {NAV.map(({ view: v, key, icon: Icon }) => (
              <button
                type="button"
                key={v}
                className="nav-item"
                aria-current={view === v ? "page" : undefined}
                onClick={() => setView(v)}
              >
                <Icon size={14} aria-hidden />
                <span>{t(key)}</span>
              </button>
            ))}
          </nav>
          <div className="topbar-user">
            <LangSwitch />
            <span className="muted truncate">{user.username}</span>
            <Button
              variant="ghost"
              size="sm"
              icon={LogOut}
              loading={logout.isPending}
              onClick={() => logout.mutate()}
            >
              {t("nav.signOut")}
            </Button>
          </div>
        </div>
      </header>

      <main className="page stagger" key={view}>
        {view === "overview" && (
          <>
            <HealthSummary />
            <ProtectionPanel />
            <PipelinePanel />
          </>
        )}
        {view === "backups" && <RecentBackups />}
        {view === "storage" && (
          <>
            <DestinationsPanel />
            <UploadTargetsPanel />
            <VerifyTargetsPanel />
          </>
        )}
        {view === "notifications" && (
          <>
            <WebhooksPanel />
            <DeliveryLog />
          </>
        )}
      </main>
    </div>
  );
}
