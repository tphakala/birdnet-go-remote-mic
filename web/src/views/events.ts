// The Events page: the full in-memory event log of the current boot, and below
// it the saved events of earlier boots when the appliance keeps them. It renders
// from the same NotificationStore as the bell, but does not hide entries in the
// per-browser dismissed set (they only count as read), so entries cleared from
// the bell stay listed here. The page is reactive: while visible, a burst of
// store "change" events coalesces into one render on the next microtask, and
// while hidden it only marks itself dirty, so a burst of events costs nothing
// off-screen. Rows are kept by id in a KeyedList and reused across renders; a row
// is rebuilt only when its rendered state (text, unread, lifecycle) changes.
//
// Every time on the page (row times, day groups, the oldest-entry caption,
// ongoing durations) comes from the entries' server uptime mapped onto the
// browser clock, so a server clock step cannot misplace or mis-measure them.
// The Previous Sessions card is the exception: an earlier boot's uptime maps to
// nothing, so its rows show the appliance clock's time as recorded. The card is
// read-only: its entries are never unread, active or counted in the tiles.

import { router } from "../lib/router.ts";
import { button, clearBusy, downloadBlob, focusDropped, focusOnOrDropped, h, iconSpan, sectionHead, setBusy, setHidden, setText, svgIcon, switchControl } from "../lib/ui.ts";
import { onPrefChange, parseBoolPref, readBoolPref, writeBoolPref } from "../lib/prefs.ts";
import { showToast } from "../components/toast.ts";
import { KeyedList } from "../lib/keyed-list.ts";
import { FilterChips } from "../components/filter-chips.ts";
import { StatTile } from "../components/stat-tile.ts";
import { RESTAMP_MS, SEVERITY_TO_TOAST, renderNotificationRow, restampRows, type ChipFacet } from "../components/notification-row.ts";
import { activeConditions, eventTimeMs, notificationKey, uptimeToMs, type CoreState } from "../lib/notifications-core.ts";
import {
  CATEGORIES,
  SEVERITIES,
  conditionLifecycles,
  dayKey,
  emptyFilter,
  exportJSON,
  facetCounts,
  filterEvents,
  filterPrevious,
  isFilterActive,
  logLayout,
  oldestCaption,
  previousLayout,
  resultCountLabel,
  rowRetained,
  rowSignature,
  rowStale,
  type EventFilter,
  type Lifecycle,
  type LogItem,
  type PreviousItem,
} from "../lib/events-core.ts";
import type { NotificationStore } from "../lib/notifications.ts";
import type { Notification, NotificationSeverity, PreviousNotification } from "../lib/types.ts";

const ICON_ALERT =
  svgIcon('<path d="M22 12h-4l-3 9L9 3l-3 9H2"></path>');
const ICON_LOG =
  svgIcon('<path d="M8 6h13"></path><path d="M8 12h13"></path><path d="M8 18h13"></path><path d="M3 6h.01"></path><path d="M3 12h.01"></path><path d="M3 18h.01"></path>');
const ICON_HISTORY =
  svgIcon('<path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"></path><path d="M3 3v5h5"></path><path d="M12 7v5l4 2"></path>');
const ICON_SEARCH =
  svgIcon('<circle cx="11" cy="11" r="8"></circle><path d="m21 21-4.3-4.3"></path>', 14);
const ICON_DOWNLOAD =
  svgIcon('<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"></path><polyline points="7 10 12 15 17 10"></polyline><line x1="12" y1="15" x2="12" y2="3"></line>', 12);
const ICON_CHECK =
  svgIcon('<path d="M20 6 9 17l-5-5"></path>', 12);
const ICON_X =
  svgIcon('<line x1="18" y1="6" x2="6" y2="18"></line><line x1="6" y1="6" x2="18" y2="18"></line>', 10, 2.5);

// Per-browser opt-out for the "/" search shortcut. A single-character shortcut
// must be possible to turn off (WCAG 2.1.4): it can fire from speech input or a
// stray keypress.
const SLASH_PREF_KEY = "remote-mic-events-slash-shortcut";

// Load-failure copy. The notice covers a failure with entries listed, the empty
// state one with nothing listed; each is spoken exactly as it reads.
// NotificationStore retries a failed load with a backoff on its own, so Retry
// only brings the next attempt forward.
const RETRY_HINT = "The page keeps retrying on its own; Retry tries again now.";
const NOTICE_TEXT = `The event log could not be loaded from the appliance, so events may be missing. ${RETRY_HINT}`;
const FAILED_TITLE = "Could not load the event log";
const FAILED_BODY = `The event log could not be loaded from the appliance. ${RETRY_HINT}`;
const RELOADED_TEXT = "Event log reloaded.";

const SEVERITY_CHIP_LABEL: Record<NotificationSeverity, string> = {
  error: "Errors",
  warning: "Warnings",
  info: "Info",
};

// CachedRow is a drawn row: the signature of the state it shows (see
// rowSignature) and the appliance boot it was drawn under. Ids restart from 1
// on an appliance restart, so a row from another boot is never reused for the
// same id.
interface CachedRow {
  sig: string;
  boot: string | null;
  el: HTMLElement;
}

// FocusMark records where keyboard focus sat inside a row before a render, so it
// can be put back if the render rebuilt or removed that row.
interface FocusMark {
  el: HTMLElement;
  list: HTMLElement;
  id: string;
  index: number;
}

// RowContext is what every row in one render shares.
interface RowContext {
  nowMs: number;
  toMs: (uptimeMs: number) => number;
  lifecycles: Map<number, Lifecycle>;
  isUnread: (n: Notification) => boolean;
  // The appliance boot the render draws, see CachedRow.
  boot: string | null;
}

// RowItem is one notification as a KeyedList item: the state its row shows,
// as rowSignature reads it, and the context to draw it with.
interface RowItem {
  key: number;
  n: Notification;
  unread: boolean;
  lifecycle: Lifecycle | undefined;
  sig: string;
  ctx: RowContext;
}

// LogEntry is a drawn line of the log: a row (id set) or a day header (id
// null, with no signature or boot).
interface LogEntry extends CachedRow {
  id: number | null;
}

function rowItem(n: Notification, ctx: RowContext): RowItem {
  const unread = ctx.isUnread(n);
  const lifecycle = ctx.lifecycles.get(n.id);
  return { key: n.id, n, unread, lifecycle, sig: rowSignature(n, unread, lifecycle), ctx };
}

export class EventsView {
  private readonly store: NotificationStore;
  private root!: HTMLElement;
  private filter: EventFilter = emptyFilter();
  private visible = false;
  private dirty = true;
  private timer: ReturnType<typeof setInterval> | null = null;
  // The local day the day headers were last drawn for. The restamp tick
  // re-renders when it changes, so "Today" rolls over to "Yesterday" at
  // midnight on a page left open with no new events.
  private renderedDay = "";
  // Set while a Retry of a failed load is in flight, so the page shows "Loading"
  // until that retry settles. It is cleared by the retry's own promise, not by
  // the next store change: an older load failing meanwhile would otherwise flip
  // the page back to the failure state while the retry may still succeed.
  private retrying = false;
  // Set while a store-driven render is queued for the next microtask, so a burst
  // of store changes (a re-sync plus live events) renders once.
  private renderScheduled = false;
  // Whether the failure notice was last announced, so it is spoken once per
  // failure rather than on every render.
  private failAnnounced = false;
  private slashShortcut = readBoolPref(SLASH_PREF_KEY, true);

  private tiles!: {
    active: StatTile;
    error: StatTile;
    warning: StatTile;
    info: StatTile;
    retained: StatTile;
  };
  private activeCard!: HTMLElement;
  private activeList!: HTMLElement;
  // The Active Issues rows by notification id. A row is rebuilt only when its
  // signature or boot changes, so an unchanged render reuses the same nodes;
  // an issue that cleared is no longer active and is dropped.
  private activeRows!: KeyedList<RowItem, CachedRow, number>;
  private activeDesc!: HTMLElement;
  private logTitle!: HTMLElement;
  private unreadPill!: HTMLElement;
  private search!: HTMLInputElement;
  private searchKbd!: HTMLElement;
  private slashInput!: HTMLInputElement;
  private sevChips!: FilterChips;
  private catChips!: FilterChips;
  private filterBar!: HTMLElement;
  private sourcePill!: HTMLElement;
  private sourcePillText!: HTMLElement;
  private resultText!: HTMLElement;
  // A visually-hidden status region that mirrors the result count, but only after
  // a USER filter change: store-driven (live-event) renders leave it untouched so
  // a screen reader is not interrupted by traffic the operator did not ask about.
  private announceEl!: HTMLElement;
  private announce = false;
  private announceTimer: ReturnType<typeof setTimeout> | null = null;
  private resetBtn!: HTMLButtonElement;
  private listEl!: HTMLElement;
  private logRows!: KeyedList<LogItem<RowItem>, LogEntry>;
  private emptyEl!: HTMLElement;
  private emptyTitle!: HTMLElement;
  private emptyBody!: HTMLElement;
  private emptyReset!: HTMLButtonElement;
  private emptyRetry!: HTMLButtonElement;
  private loadNotice!: HTMLElement;
  private noticeRetry!: HTMLButtonElement;
  // Set while the notice's Retry is in flight. Its busy state is aria-disabled,
  // which does not stop a click, so this keeps a second press from stacking
  // another load.
  private noticeRetrying = false;
  private retentionNote!: HTMLElement;
  private previousCard!: HTMLElement;
  private previousCount!: HTMLElement;
  private previousList!: HTMLElement;
  private previousRows!: KeyedList<PreviousItem, HTMLElement>;
  private previousEmpty!: HTMLElement;
  // The keys of every saved entry, shown or filtered out, so a row the filter
  // hid is held for a quick un-filter and one the appliance dropped is not.
  private previousKeys = new Set<string>();

  constructor(store: NotificationStore) {
    this.store = store;
    const root = document.getElementById("view-events");
    if (!root) {
      console.error("Events view container (#view-events) not found.");
      return;
    }
    this.root = root;
    this.build();

    this.store.on("change", () => this.scheduleRender());
    router.on("route", (view) => {
      this.setVisible(view === "events");
    });
    document.addEventListener("keydown", this.onKeydown);
    // A "/" shortcut change saved in another tab applies here at once (the
    // storage event fires only in the other tabs); a cleared storage (key
    // null) means the default, on.
    onPrefChange((key) => key === SLASH_PREF_KEY, ({ newValue }) => {
      const on = parseBoolPref(newValue, true);
      if (on === this.slashShortcut) return;
      this.slashShortcut = on;
      this.slashInput.checked = on;
      this.applySlashShortcut();
    });
    this.setVisible(router.getCurrentView() === "events");
  }

  // ---------- construction ----------

  private build(): void {
    this.tiles = {
      active: new StatTile({ label: "Active Issues", tone: "ok" }),
      error: new StatTile({ label: "Errors", tone: "error", onClick: () => this.soloSeverity("error") }),
      warning: new StatTile({ label: "Warnings", tone: "warn", onClick: () => this.soloSeverity("warning") }),
      info: new StatTile({ label: "Info", tone: "info", onClick: () => this.soloSeverity("info") }),
      retained: new StatTile({ label: "Retained", tone: "neutral" }),
    };
    const tilesEl = h("div", { class: "ev-tiles" }, this.tiles.active.el, this.tiles.error.el, this.tiles.warning.el, this.tiles.info.el, this.tiles.retained.el);

    this.root.append(tilesEl, this.buildActiveCard(), this.buildLogCard(), this.buildPreviousCard());
  }

  private buildActiveCard(): HTMLElement {
    const card = h("section", { class: "config-section-card ev-active-card", "aria-label": "Active Issues", hidden: true });
    const { head, descEl } = sectionHead(ICON_ALERT, "Active Issues", "", "ev-section-head");
    head.append(h("div", { class: "ev-head-actions" }));
    this.activeDesc = descEl;
    this.activeList = h("div", { class: "ev-list ev-active-list" });
    // The active card's title is an h2 with no day headers, so its rows are h3.
    this.activeRows = new KeyedList<RowItem, CachedRow, number>(this.activeList, {
      key: (it) => it.key,
      create: (it) => this.newRow(it, "h3"),
      nodes: (e) => [e.el],
      stale: (e, it) => rowStale(e.sig, e.boot, it.sig, it.ctx.boot),
    });
    card.append(head, this.activeList);
    this.activeCard = card;
    return card;
  }

  private buildLogCard(): HTMLElement {
    const card = h("section", { class: "config-section-card ev-log-card", "aria-label": "Event Log" });
    const { head, titleEl } = sectionHead(
      ICON_LOG,
      "Event Log",
      "Recent events from this boot, including those cleared from the bell.",
      "ev-section-head",
    );
    // Focus lands here when the row holding keyboard focus disappears (a
    // condition clears, or the ring trims it); see restoreFocus.
    titleEl.tabIndex = -1;
    this.logTitle = titleEl;
    this.unreadPill = h("span", { class: "ev-unread-pill", hidden: true });
    titleEl.append(this.unreadPill);

    head.append(h("div", { class: "ev-head-actions" },
      button({ variant: "secondary", icon: ICON_CHECK, label: "Mark all read", onClick: () => this.store.markAllRead() }),
      button({ variant: "secondary", icon: ICON_DOWNLOAD, label: "Export", title: "Download the shown events as JSON", onClick: () => this.exportShown() }),
    ));

    // Toolbar: search plus the two facet groups.
    this.search = h("input", {
      type: "search",
      class: "field-input ev-search-input",
      placeholder: "Search title, message or source",
      "aria-label": "Search events",
      autocomplete: "off",
      spellcheck: "false",
    });
    this.search.addEventListener("input", () => {
      this.filter.query = this.search.value;
      this.render();
      // Announce the result count only once typing settles, so a screen reader is
      // not interrupted on every keystroke. render() has already refreshed the
      // visible resultText; the timer mirrors its final text into the status region.
      this.cancelAnnounce();
      this.announceTimer = window.setTimeout(() => {
        this.announceTimer = null;
        setText(this.announceEl, this.filterAnnouncement());
      }, 500);
    });
    this.searchKbd = h("kbd", { class: "ev-search-kbd", "aria-hidden": "true" }, "/");
    const searchWrap = h("label", { class: "ev-search" }, iconSpan(ICON_SEARCH, "ev-search-icon"), this.search, this.searchKbd);
    this.applySlashShortcut();

    this.sevChips = new FilterChips({
      label: "Severity",
      options: SEVERITIES.map((s) => ({ value: s, label: SEVERITY_CHIP_LABEL[s], tone: SEVERITY_TO_TOAST[s] })),
      onChange: (sel) => {
        this.filter.severities = sel as Set<NotificationSeverity>;
        this.announce = true;
        this.render();
      },
    });
    this.catChips = new FilterChips({
      label: "Category",
      options: CATEGORIES.map((c) => ({ value: c, label: c })),
      onChange: (sel) => {
        this.filter.categories = sel;
        this.announce = true;
        this.render();
      },
    });
    // The "/" shortcut switch sits beside the search box it jumps to, where an
    // operator looking for it will look.
    const toolbar = h(
      "div",
      { class: "ev-toolbar" },
      h("div", { class: "ev-search-row" }, searchWrap, this.buildSlashToggle()),
      h("div", { class: "ev-facets" }, this.sevChips.el, this.catChips.el),
    );

    // Filter status line: an optional source pill, the result count, Reset.
    this.sourcePillText = h("span", { class: "mono" });
    this.sourcePill = h(
      "button",
      { type: "button", class: "ev-source-pill", hidden: true },
      h("span", { class: "ev-source-pill-key" }, "Source"),
      this.sourcePillText,
      iconSpan(ICON_X, "ev-source-pill-x"),
    );
    this.sourcePill.addEventListener("click", () => {
      this.filter.source = null;
      this.announce = true;
      this.render();
      // The render hides the pill, which would drop focus to the body; move it to
      // the search box (as resetFilters does).
      this.search.focus();
    });
    this.resultText = h("span", { class: "ev-result-text" });
    this.announceEl = h("span", { class: "visually-hidden", role: "status" });
    this.resetBtn = h("button", { type: "button", class: "btn-link ev-reset" }, "Reset filters");
    this.resetBtn.addEventListener("click", () => this.resetFilters());
    this.filterBar = h("div", { class: "ev-filterbar" }, this.sourcePill, this.resultText, this.announceEl, this.resetBtn);

    // A failed snapshot while entries are listed (live events, or an earlier
    // snapshot): the log may be missing events, so say so and offer Retry. With
    // nothing listed the empty state below carries the failure instead.
    this.noticeRetry = button({ variant: "secondary", label: "Retry", onClick: () => this.retryFromNotice() });
    this.loadNotice = h("div", { class: "ev-load-notice", hidden: true }, h("p", { class: "ev-load-notice-text" }, NOTICE_TEXT), this.noticeRetry);

    this.listEl = h("div", { class: "ev-list ev-log-list" });
    // The log's rows and day headers share one list. Rows sit under h3 day
    // headers, so their titles are h4. Day headers carry no boot: they key on
    // the calendar day, not an id, so they outlive an appliance restart.
    this.logRows = new KeyedList<LogItem<RowItem>, LogEntry>(this.listEl, {
      key: (it) => it.key,
      create: (it) =>
        it.kind === "day"
          ? { el: h("h3", { class: "ev-day" }, it.label), sig: "", boot: null, id: null }
          : { ...this.newRow(it.n, "h4"), id: it.n.key },
      nodes: (e) => [e.el],
      // A repeated day label gets a fresh header every render.
      stale: (e, it) => (it.kind === "day" ? it.repeat : rowStale(e.sig, e.boot, it.n.sig, it.n.ctx.boot)),
      // A row filtered out or trimmed is dropped once the server no longer
      // retains it; one merely filtered out stays held for a quick un-filter. A
      // row from another boot is never reused.
      retain: (e) => {
        const state = this.store.getState();
        return rowRetained(e.boot, state.bootId, e.id !== null && state.items.has(e.id));
      },
    });

    this.emptyTitle = h("p", { class: "ev-empty-title" });
    this.emptyBody = h("p", { class: "ev-empty-body" });
    this.emptyReset = button({ variant: "secondary", label: "Reset filters", onClick: () => this.resetFilters() });
    this.emptyRetry = button({ variant: "secondary", label: "Retry", onClick: () => this.retryLoad() });
    this.emptyEl = h("div", { class: "ev-empty", hidden: true }, this.emptyTitle, this.emptyBody, this.emptyReset, this.emptyRetry);

    this.retentionNote = h("p", { class: "ev-retention-note" });
    const foot = h("div", { class: "ev-log-foot" }, this.retentionNote);

    card.append(head, toolbar, this.filterBar, this.loadNotice, this.listEl, this.emptyEl, foot);
    return card;
  }

  // buildPreviousCard is the saved history of earlier boots. It has no controls
  // of its own: the log's search and filters narrow it too.
  private buildPreviousCard(): HTMLElement {
    const card = h("section", { class: "config-section-card ev-previous-card", "aria-label": "Previous Sessions", hidden: true });
    const { head } = sectionHead(
      ICON_HISTORY,
      "Previous Sessions",
      "Saved events from before the appliance last restarted. Times are from the appliance's own clock and may be wrong if it was not yet set.",
      "ev-section-head",
    );
    this.previousCount = h("span", { class: "ev-result-text" });
    this.previousList = h("div", { class: "ev-list ev-previous-list" });
    // Session headers are h3 and rows h4, as the log's day headers and rows are.
    // A saved entry never changes, so a line is drawn once and never goes stale.
    this.previousRows = new KeyedList<PreviousItem, HTMLElement>(this.previousList, {
      key: (it) => it.key,
      create: (it) =>
        it.kind === "session"
          ? h("h3", { class: "ev-day" }, it.label)
          : renderNotificationRow(it.n, { nowMs: NaN, toMs: () => NaN, full: true, recorded: true, headingLevel: "h4", onChip: this.onChip }),
      nodes: (el) => [el],
      retain: (_el, key) => this.previousKeys.has(key),
    });
    this.previousEmpty = h("p", { class: "ev-empty-body" });
    card.append(
      head,
      h("div", { class: "ev-filterbar" }, this.previousCount),
      this.previousList,
      h("div", { class: "ev-empty" }, this.previousEmpty),
      h("div", { class: "ev-log-foot" }, h("p", { class: "ev-retention-note" }, "Only the most recent events are saved, without their details, and those from the last minutes before a power cut may be missing.")),
    );
    this.previousCard = card;
    return card;
  }

  // buildSlashToggle is the per-browser switch for the "/" shortcut.
  private buildSlashToggle(): HTMLElement {
    const { el, input } = switchControl({
      label: "Use / to jump to search",
      extraClass: "ev-shortcut-toggle",
      checked: this.slashShortcut,
    });
    this.slashInput = input;
    input.addEventListener("change", () => {
      this.slashShortcut = input.checked;
      writeBoolPref(SLASH_PREF_KEY, input.checked);
      this.applySlashShortcut();
    });
    return el;
  }

  // applySlashShortcut shows the key hint and advertises the shortcut only while
  // it is on.
  private applySlashShortcut(): void {
    setHidden(this.searchKbd, !this.slashShortcut);
    if (this.slashShortcut) this.search.setAttribute("aria-keyshortcuts", "/");
    else this.search.removeAttribute("aria-keyshortcuts");
  }

  // ---------- visibility and timers ----------

  private setVisible(on: boolean): void {
    if (on === this.visible) return;
    this.visible = on;
    if (on) {
      if (this.dirty) this.render();
      else this.tick();
      this.timer = setInterval(() => this.tick(), RESTAMP_MS);
    } else {
      if (this.timer !== null) {
        clearInterval(this.timer);
        this.timer = null;
      }
      // A pending search announcement must not speak once the page is gone.
      this.cancelAnnounce();
    }
  }

  // tick refreshes the times in place, or re-renders once the local day has
  // changed since the last render so the day headers and the oldest-entry
  // caption roll over.
  private tick(): void {
    if (dayKey(Date.now()) !== this.renderedDay) {
      this.render();
      return;
    }
    const state = this.store.getState();
    restampRows(this.root, (u) => uptimeToMs(state, u));
  }

  // cancelAnnounce drops a pending debounced search announcement.
  private cancelAnnounce(): void {
    if (this.announceTimer !== null) {
      clearTimeout(this.announceTimer);
      this.announceTimer = null;
    }
  }

  // "/" jumps to the search box while the page is showing, unless the operator
  // turned the shortcut off or is already typing somewhere.
  private readonly onKeydown = (e: KeyboardEvent): void => {
    if (!this.visible || !this.slashShortcut || e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey) return;
    const t = e.target as HTMLElement | null;
    if (t && (t.isContentEditable || t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT")) return;
    e.preventDefault();
    this.search.focus();
  };

  // ---------- filter actions ----------

  private soloSeverity(sev: NotificationSeverity): void {
    const only = this.filter.severities.size === 1 && this.filter.severities.has(sev);
    this.filter.severities = only ? new Set() : new Set([sev]);
    this.announce = true;
    this.render();
  }

  private onChip = (facet: ChipFacet, value: string): void => {
    if (facet === "source") this.filter.source = value;
    else this.filter.categories = new Set([value]);
    this.announce = true;
    this.render();
  };

  private resetFilters(): void {
    // Reset announces immediately; a search announcement still pending would
    // repeat it half a second later.
    this.cancelAnnounce();
    this.filter = emptyFilter();
    this.search.value = "";
    this.announce = true;
    this.render();
    this.search.focus();
  }

  // retryLoad is the empty state's Retry: with nothing listed the page switches
  // to "Loading" until this retry settles.
  private retryLoad(): void {
    this.retrying = true;
    // Empty the status region first: setText writes only on change, so a repeat
    // failure would otherwise leave the same text in place and say nothing.
    setText(this.announceEl, "");
    this.render();
    // The Retry button is hidden by that render; keep keyboard focus on the page
    // without scrolling it.
    this.logTitle.focus({ preventScroll: true });
    // Settle from this retry's own outcome (see retrying). Its change event may
    // already have rendered with retrying still set, so render once more.
    void this.store
      .load()
      .then((ok) => {
        if (ok) setText(this.announceEl, RELOADED_TEXT);
      })
      .finally(() => {
        this.retrying = false;
        this.scheduleRender();
      });
  }

  // retryFromNotice is the failure notice's Retry. The listed entries stay, so
  // the notice stays up with its button busy (and focused) until the retry
  // settles, rather than flashing a loading state over a usable list.
  private retryFromNotice(): void {
    if (this.noticeRetrying) return;
    this.noticeRetrying = true;
    const btn = this.noticeRetry;
    setBusy(btn, "Retrying");
    setText(this.announceEl, "");
    void this.store
      .load()
      .then((ok) => {
        if (ok) {
          setText(this.announceEl, RELOADED_TEXT);
          // Success hides the notice (on the change render, which may already
          // have run), so a focused Retry would drop focus to the body. Move it
          // to the log heading without scrolling.
          if (focusOnOrDropped(btn)) this.logTitle.focus({ preventScroll: true });
        } else if (this.store.hasFailed()) {
          // Still failing: the notice stayed up, so say it again.
          setText(this.announceEl, NOTICE_TEXT);
        }
      })
      .finally(() => {
        this.noticeRetrying = false;
        clearBusy(btn, "Retry");
      });
  }

  private exportShown(): void {
    const state = this.store.getState();
    const shown = filterEvents(state.items.values(), this.filter);
    const previous = state.previous && filterPrevious(state.previous, this.filter);
    if (shown.length === 0 && !previous?.length) {
      showToast("Nothing to export", "warn");
      return;
    }
    const json = exportJSON(shown, state.bootId, new Date().toISOString(), state.anchor, previous);
    downloadBlob(
      new Blob([json], { type: "application/json" }),
      `remote-mic-events-${new Date().toISOString().replace(/[:.]/g, "-")}.json`,
    );
  }

  // ---------- focus ----------

  // captureFocus notes the row control holding keyboard focus, if any.
  private captureFocus(): FocusMark | null {
    const a = document.activeElement;
    if (!(a instanceof HTMLElement) || !this.root.contains(a)) return null;
    const row = a.closest<HTMLElement>(".notif-row[data-id]");
    const list = row?.parentElement;
    if (!row || !list || row.dataset.id === undefined) return null;
    const controls = Array.from(row.querySelectorAll<HTMLElement>("button"));
    return { el: a, list, id: row.dataset.id, index: controls.indexOf(a) };
  }

  // restoreFocus runs after a render. When the focused control's row was rebuilt,
  // focus moves to the same control in the new row; when the row is gone, to the
  // Event log heading, so keyboard focus never falls back to the page body.
  private restoreFocus(mark: FocusMark | null): void {
    if (!mark || (mark.el.isConnected && document.activeElement === mark.el)) return;
    // A user action during the render may have moved focus on purpose.
    if (!focusDropped()) return;
    const row = mark.list.querySelector<HTMLElement>(`.notif-row[data-id="${CSS.escape(mark.id)}"]`);
    const controls = row ? Array.from(row.querySelectorAll<HTMLElement>("button")) : [];
    const target = controls[mark.index] ?? controls[0] ?? this.logTitle;
    // The fallback can sit far from the vanished row; keep the viewport where
    // the operator left it rather than jumping to the heading.
    target.focus({ preventScroll: true });
  }

  // ---------- render ----------

  // scheduleRender coalesces store-driven renders: a burst of changes in one
  // task renders once, on the next microtask. While hidden the page only marks
  // itself dirty and renders on showing.
  private scheduleRender(): void {
    if (!this.visible) {
      this.dirty = true;
      return;
    }
    if (this.renderScheduled) return;
    this.renderScheduled = true;
    queueMicrotask(() => {
      this.renderScheduled = false;
      if (this.visible) this.render();
      else this.dirty = true;
    });
  }

  private render(): void {
    const focus = this.captureFocus();
    this.renderAll();
    this.restoreFocus(focus);
  }

  private renderAll(): void {
    this.dirty = false;
    const state = this.store.getState();
    const nowMs = Date.now();
    this.renderedDay = dayKey(nowMs);
    const items = [...state.items.values()];
    const ctx: RowContext = {
      nowMs,
      toMs: (u) => uptimeToMs(state, u),
      lifecycles: conditionLifecycles(items),
      isUnread: (n) => n.id > state.readWatermark && !state.dismissed.has(n.id),
      boot: state.bootId,
    };

    // Before the first snapshot an empty items list is "not fetched yet", not
    // "no events"; show a loading state instead of asserting. A failed load is
    // shown whether or not entries are listed: live events (or an earlier
    // snapshot) do not make the log complete, so it stays visible with Retry.
    const loading = !this.store.hasLoaded() && items.length === 0;
    const failed = this.store.hasFailed() && !this.retrying;

    setText(
      this.retentionNote,
      state.previous === null
        ? `Kept in memory only: the appliance holds the most recent ${state.capacity} events plus any issue still in effect, and the log starts empty after a restart.`
        : `The log holds the most recent ${state.capacity} events since the appliance started, plus any issue still in effect. After a restart, saved events are listed under Previous Sessions.`,
    );

    // activeConditions is pure over state; compute it once and share it with the
    // tiles and the active-issues card rather than deriving it twice.
    const active = activeConditions(state);
    this.renderTiles(state, items, nowMs, active, loading, failed);
    this.renderActive(active, ctx);

    // Facet chips and their counts. The filter narrows Previous Sessions too, so
    // a chip counts both lists.
    const counts = facetCounts(state.previous ? [...items, ...state.previous] : items, this.filter);
    this.sevChips.setSelected(this.filter.severities);
    this.sevChips.setCounts(new Map(Object.entries(counts.severity)));
    this.catChips.setSelected(this.filter.categories);
    this.catChips.setCounts(counts.category);
    for (const s of SEVERITIES) {
      this.tiles[s].setPressed(this.filter.severities.size === 1 && this.filter.severities.has(s));
    }

    const shown = filterEvents(items, this.filter);
    const filterActive = isFilterActive(this.filter);

    // Filter status line.
    setHidden(this.sourcePill, this.filter.source === null);
    setText(this.sourcePillText, this.filter.source ?? "");
    this.sourcePill.setAttribute("aria-label", `Source ${this.filter.source ?? ""}, remove filter`);
    const resultLabel = resultCountLabel(shown.length, items.length, filterActive, loading);
    setText(this.resultText, resultLabel);
    const previousShown = this.renderPrevious(state.previous, filterActive);
    // Mirror the count into the status region only for a user filter change; a
    // store-driven (live-event) render leaves announce false so it stays silent.
    if (this.announce) {
      setText(this.announceEl, this.filterAnnouncement());
      this.announce = false;
    }
    // Speak a load failure once when it appears; it is not a user filter change,
    // but the page would otherwise sit silently on an error.
    // It is spoken as it reads: the notice's text with entries listed, else the
    // empty state's title and body.
    if (failed && !this.failAnnounced) {
      setText(this.announceEl, items.length > 0 ? NOTICE_TEXT : `${FAILED_TITLE}. ${FAILED_BODY}`);
    }
    this.failAnnounced = failed;
    setHidden(this.resetBtn, !filterActive);

    const unread = items.filter(ctx.isUnread).length;
    setText(this.unreadPill, `${unread} unread`);
    setHidden(this.unreadPill, unread === 0);

    this.renderList(state, shown, ctx);

    // Empty states: the load failed, nothing fetched yet, nothing at all, or
    // nothing matching the filter.
    const empty = shown.length === 0;
    // The notice covers a failure with entries listed; the empty state below
    // covers one with nothing listed, so the two never show together.
    setHidden(this.loadNotice, !(failed && items.length > 0));
    setHidden(this.emptyEl, !empty);
    setHidden(this.listEl, empty);
    setHidden(this.emptyRetry, !(empty && failed && items.length === 0));
    if (empty) {
      if (items.length === 0) {
        if (failed) {
          setText(this.emptyTitle, FAILED_TITLE);
          setText(this.emptyBody, FAILED_BODY);
        } else if (loading) {
          setText(this.emptyTitle, "Loading events");
          setText(this.emptyBody, "Waiting for the event log from the appliance.");
        } else {
          setText(this.emptyTitle, "No events yet");
          setText(this.emptyBody, "Device, audio, stream, system and config events appear here as they happen.");
        }
        setHidden(this.emptyReset, true);
      } else {
        setText(this.emptyTitle, "No matching events");
        setText(this.emptyBody, previousShown > 0 ? "Nothing since the last restart matches the current filters. Previous Sessions has matches." : "Nothing retained matches the current filters.");
        setHidden(this.emptyReset, false);
      }
    }
  }

  // filterAnnouncement is what a filter change says: the log's result count, and
  // that of Previous Sessions when the card shows.
  private filterAnnouncement(): string {
    const log = this.resultText.textContent ?? "";
    return this.previousCard.hidden ? log : `${log}. Previous Sessions: ${this.previousCount.textContent ?? ""}`;
  }

  // renderPrevious draws the saved history (null hides the card: the appliance
  // keeps none) and returns how many of its entries pass the filter.
  private renderPrevious(previous: PreviousNotification[] | null, filterActive: boolean): number {
    const entries = previous ?? [];
    const layout = previousLayout(entries, this.filter);
    const shown = layout.filter((it) => it.kind === "row").length;
    this.previousKeys = new Set(entries.map((n) => `row:${notificationKey(n)}`));
    this.previousRows.sync(layout);
    setText(this.previousCount, resultCountLabel(shown, entries.length, filterActive, false));
    setText(
      this.previousEmpty,
      shown > 0 ? "" : entries.length > 0 ? "No saved events match the current filters." : "No saved events yet. Events saved in this session are listed here after the appliance restarts.",
    );
    setHidden(this.previousList, shown === 0);
    setHidden(this.previousEmpty.parentElement as HTMLElement, shown > 0);
    setHidden(this.previousCard, previous === null);
    return shown;
  }

  private renderTiles(state: CoreState, items: Notification[], nowMs: number, active: Notification[], loading: boolean, failed: boolean): void {
    if (loading) {
      // No snapshot yet: every count is unknown, so show a dash rather than
      // asserting zeros the fetch has not confirmed.
      this.tiles.active.set("-", failed ? "Unavailable" : "Loading");
      this.tiles.active.setTone("neutral");
      this.tiles.active.setAlert(false);
      this.tiles.error.set("-", "");
      this.tiles.warning.set("-", "");
      this.tiles.info.set("-", "");
      this.tiles.retained.set("-", "");
      return;
    }
    if (failed && active.length === 0) {
      // The last load failed, so a condition raised since the last good snapshot
      // may be missing: zero is not a confirmed "All clear".
      this.tiles.active.set("0", "Possibly incomplete");
      this.tiles.active.setTone("neutral");
      this.tiles.active.setAlert(false);
    } else {
      this.tiles.active.set(String(active.length), active.length === 0 ? "All clear" : "Still in effect");
      // Red only when something is wrong: a clear board reads in the OK tone.
      this.tiles.active.setTone(active.length > 0 ? "error" : "ok");
      this.tiles.active.setAlert(active.length > 0);
    }

    const bySev: Record<NotificationSeverity, number> = { error: 0, warning: 0, info: 0 };
    let oldest: Notification | null = null;
    for (const n of items) {
      if (n.severity in bySev) bySev[n.severity]++;
      if (!oldest || n.id < oldest.id) oldest = n;
    }
    this.tiles.error.set(String(bySev.error), "In log");
    this.tiles.warning.set(String(bySev.warning), "In log");
    this.tiles.info.set(String(bySev.info), "In log");

    const caption = oldest ? oldestCaption(eventTimeMs(state, oldest), nowMs) : "";
    this.tiles.retained.set(`${items.length}`, caption || "In memory");
  }

  // newRow draws a row for a notification and records what it was drawn from.
  private newRow(it: RowItem, headingLevel: "h3" | "h4"): CachedRow {
    const { n, ctx } = it;
    const el = renderNotificationRow(n, { nowMs: ctx.nowMs, toMs: ctx.toMs, full: true, headingLevel, unread: it.unread, lifecycle: it.lifecycle, onChip: this.onChip });
    return { sig: it.sig, boot: ctx.boot, el };
  }

  private renderActive(active: Notification[], ctx: RowContext): void {
    const sorted = active.toSorted((a, b) => b.id - a.id);
    setHidden(this.activeCard, sorted.length === 0);
    setText(
      this.activeDesc,
      `${sorted.length} ${sorted.length === 1 ? "issue is" : "issues are"} still in effect. They clear on their own when the appliance recovers.`,
    );
    this.activeRows.sync(sorted.map((n) => rowItem(n, ctx)));
    // Reused rows carry the times they were drawn with; bring them up to date.
    restampRows(this.activeList, ctx.toMs);
  }

  private renderList(state: CoreState, shown: Notification[], ctx: RowContext): void {
    const layout = logLayout(shown, (n) => eventTimeMs(state, n), ctx.nowMs);
    this.logRows.sync(layout.map((it): LogItem<RowItem> => (it.kind === "day" ? it : { kind: "row", key: it.key, n: rowItem(it.n, ctx) })));
    // Reused rows carry the times they were drawn with; bring them up to date.
    restampRows(this.listEl, ctx.toMs);
  }
}
