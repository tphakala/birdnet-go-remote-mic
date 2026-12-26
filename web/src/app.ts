import { isViewName } from "./lib/router-core.ts";
import { router } from "./lib/router.ts";
import { store } from "./lib/store.ts";
import { DashboardView } from "./views/dashboard.ts";
import { SystemView } from "./views/system.ts";
import { EventsView } from "./views/events.ts";
import { NotificationStore } from "./lib/notifications.ts";
import { NotificationCenter } from "./components/notification-center.ts";
import { initLoginModal } from "./components/login-modal.ts";
import { applyStoredToken } from "./lib/auth.ts";
import { needsNotificationsFallback } from "./lib/dashboard-core.ts";
import { initTheme, PREFERS_LIGHT_QUERY, THEME_KEY, type Theme, type ThemeMode } from "./lib/theme.ts";
import { onPrefChange, prefSaveNotice } from "./lib/prefs.ts";
import { ERROR_TTL_MS, showToast } from "./components/toast.ts";
import { MenuButton } from "./components/menu-button.ts";
import { setAttr, svgIcon } from "./lib/ui.ts";
import { AboutView } from "./views/about.ts";

// How long the boot waits for the stream's connect re-sync to deliver the
// notifications snapshot before loading it directly (see init).
const NOTIFICATIONS_FALLBACK_MS = 3000;

// How long the "preferences not saved" warning stays up: as long as an error
// toast, since it is two sentences and can appear while the whole page changes
// colour.
const SAVE_FAILED_TOAST_MS = ERROR_TTL_MS;

// Icons for the theme menu's items (static, trusted markup), matching the
// header button's icons in index.html.
const ICON_SYSTEM = svgIcon('<rect width="20" height="14" x="2" y="3" rx="2"></rect><line x1="8" x2="16" y1="21" y2="21"></line><line x1="12" x2="12" y1="17" y2="21"></line>', 14);
const ICON_SUN = svgIcon('<circle cx="12" cy="12" r="4"></circle><path d="M12 2v2"></path><path d="M12 20v2"></path><path d="m4.93 4.93 1.41 1.41"></path><path d="m17.66 17.66 1.41 1.41"></path><path d="M2 12h2"></path><path d="M20 12h2"></path><path d="m6.34 17.66-1.41 1.41"></path><path d="m19.07 4.93-1.41 1.41"></path>', 14);
const ICON_MOON = svgIcon('<path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"></path>', 14);

const MODE_LABEL: Record<ThemeMode, string> = { system: "System", light: "Light", dark: "Dark" };

class App {
  public init(): void {
    // One notice for every browser preference the operator chose that cannot
    // be saved (a Light or Dark theme, hidden channels, the Events / shortcut,
    // read marks after Mark all read or Clear all): a warning, held long enough
    // to read, since it explains why choices appear to reset on reload.
    prefSaveNotice.setHandler(() =>
      showToast(
        "This browser could not save your preferences, so they reset on reload. Allow site data for this address in the browser settings, or free up browser storage, to keep them.",
        "warn",
        SAVE_FAILED_TOAST_MS,
      ),
    );
    this.initTheme();
    this.initNav();
    initLoginModal();

    // Construct the notification store (and its bell) before polling starts so
    // its "connection" subscription is in place when startPolling opens the SSE
    // stream; the store re-syncs the snapshot on every (re)connect.
    const notifications = new NotificationStore();
    new NotificationCenter(notifications);
    // A config read that was under way when the page was hidden must not start a
    // load; showing the page reads the config again at once.
    store.on("config", (cfg) => {
      if (!document.hidden) notifications.historyConfigured(cfg.notifications?.history ?? false);
    });
    this.initViews(notifications);

    router.init();
    // A hidden page (a background tab, a minimized window) pauses the poll, and
    // showing it again refreshes at once; see AppStore.setPageHidden.
    store.setPageHidden(document.hidden);
    document.addEventListener("visibilitychange", () => store.setPageHidden(document.hidden));
    // Push a stored token into the clients before the first request so a
    // token-gated appliance loads without a prompt on a returning browser.
    applyStoredToken();
    // The stream's connect re-syncs the notifications snapshot, and that load
    // is the one that must run: it follows the subscription, so nothing raised
    // between the snapshot and the stream is missed; a direct load here would
    // fetch it a second time. Load directly only as a fallback, when no snapshot
    // has arrived shortly after the app starts (a stream that cannot connect, or
    // a proxy that buffers it), after boot or after a login alike. The stream
    // being down is the trigger too, not only a snapshot never loaded: after a
    // re-login the previous session's snapshot would otherwise count as fresh.
    const armNotificationsFallback = (): void => {
      window.setTimeout(() => {
        if (needsNotificationsFallback(notifications.hasLoaded(), store.getState().connected)) void notifications.load();
      }, NOTIFICATIONS_FALLBACK_MS);
    };
    store.on("authok", armNotificationsFallback);
    void store.start().then((running) => {
      if (running) armNotificationsFallback();
    });
  }

  // The mode and the live OS follow live in lib/theme.ts; this hands it the
  // page's objects and binds the header menu button to it. A storage-blocked
  // browser (site data blocked, storage full) still switches the theme,
  // and learns once why it will not stick.
  private initTheme(): void {
    let media: MediaQueryList | null = null;
    try {
      media = window.matchMedia(PREFERS_LIGHT_QUERY);
    } catch {
      /* matchMedia unavailable: no live follow */
    }
    const btn = document.getElementById("theme-menu-btn");
    let menu: MenuButton | null = null;
    // The label spells out the mode and the theme it shows, and the title
    // repeats it word for word, so a screen reader does not read the tooltip
    // again as a description.
    const show = (mode: ThemeMode, theme: Theme): void => {
      if (!btn) return;
      const label = mode === "system" ? `Theme: System (${MODE_LABEL[theme]})` : `Theme: ${MODE_LABEL[mode]}`;
      setAttr(btn, "aria-label", label);
      setAttr(btn, "title", label);
      setAttr(btn, "data-mode", mode);
      menu?.set(mode);
    };
    const controller = initTheme({
      root: document.documentElement,
      storage: () => window.localStorage,
      media,
      // Only localStorage holds the theme; a sessionStorage change is not ours.
      onStorage: (listener) => onPrefChange((key) => key === THEME_KEY, listener),
      onApply: show,
      onSaveFailed: () => prefSaveNotice.report(),
    });
    if (!btn) return;
    menu = new MenuButton(btn, {
      label: "Theme",
      choices: [
        { value: "system", label: "System", icon: ICON_SYSTEM },
        { value: "light", label: "Light", icon: ICON_SUN },
        { value: "dark", label: "Dark", icon: ICON_MOON },
      ],
      onSelect: (v) => {
        if (v === "system" || v === "light" || v === "dark") controller.setMode(v);
      },
    });
    menu.set(controller.mode());
  }

  private initNav(): void {
    document.querySelectorAll<HTMLElement>(".nav-item").forEach((btn) => {
      btn.addEventListener("click", () => {
        const view = btn.dataset.view;
        if (isViewName(view)) router.navigate(view);
      });
    });
  }

  private initViews(notifications: NotificationStore): void {
    new DashboardView();
    new EventsView(notifications);
    new SystemView();
    new AboutView();
  }
}

// Boot application on DOM ready
document.addEventListener("DOMContentLoaded", () => {
  const app = new App();
  app.init();
});
