import { Emitter } from "./emitter.ts";
import { documentTitle, isViewName, type ViewName } from "./router-core.ts";

export class Router extends Emitter<{ route: ViewName }> {
  private currentView: ViewName = "dashboard";

  constructor() {
    super();
    window.addEventListener("hashchange", () => this.handleHashChange(true));
  }

  public init(): void {
    // The first route comes from the page load, not a navigation, so focus stays
    // where the browser put it.
    this.handleHashChange(false);
  }

  public getCurrentView(): ViewName {
    return this.currentView;
  }

  public navigate(view: ViewName): void {
    window.location.hash = `#/${view}`;
  }

  private handleHashChange(moveFocus: boolean): void {
    const rawHash = window.location.hash.replace(/^#\/?/, "");
    const view: ViewName = isViewName(rawHash) ? rawHash : "dashboard";

    const changed = view !== this.currentView;
    this.currentView = view;
    if (changed) this.closeSelectList();
    this.updateDOM(view);
    this.emit("route", view);
    // A hash route swaps the content without a page load, so a keyboard or screen
    // reader user would otherwise be left on the nav link with no cue that the
    // page changed. Move focus to the active view's section (tabindex=-1), whose
    // own label says where they landed (the main landmark reads the same on
    // every page), but only on an actual view change. A plain focus() would
    // scroll a view taller than the window so its top meets the viewport,
    // pushing the header out of sight, so every view opens at the top instead.
    if (moveFocus && changed) {
      document.getElementById(`view-${view}`)?.focus({ preventScroll: true });
      window.scrollTo(0, 0);
    }
  }

  // closeSelectList closes a select's open list in the view being left, as Back
  // from the keyboard leaves it. The list styled with base-select is a popover:
  // hiding the view only hides it, and it would show again with the view. No
  // method closes it, but taking its select out of the page does. While such a
  // list is open, one of its options holds the focus.
  private closeSelectList(): void {
    const active = document.activeElement;
    if (!(active instanceof HTMLOptionElement)) return;
    const select = active.closest("select");
    select?.replaceWith(select);
  }

  private updateDOM(activeView: ViewName): void {
    const title = documentTitle(activeView);
    if (document.title !== title) document.title = title;
    // Hide all view containers and show the active one
    document.querySelectorAll<HTMLElement>(".view-container").forEach((el) => {
      const viewAttr = el.id.replace("view-", "");
      if (viewAttr === activeView) {
        el.style.display = "flex";
      } else {
        el.style.display = "none";
      }
    });

    // Update active state on nav items. aria-current tells assistive tech which
    // link is the current page; the class alone is only visual.
    document.querySelectorAll<HTMLElement>(".nav-item").forEach((btn) => {
      const current = btn.dataset.view === activeView;
      btn.classList.toggle("active", current);
      if (current) btn.setAttribute("aria-current", "page");
      else btn.removeAttribute("aria-current");
    });
  }
}

export const router = new Router();
