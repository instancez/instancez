/** The CSS Chakra emitted for an element's classes. */
export function ruleOf(el: Element | null): string {
  if (!el) throw new Error("no element to read styles from");
  const css = Array.from(document.querySelectorAll("style"), (s) => s.textContent).join("\n");
  return Array.from(el.classList, (cls) => {
    const at = css.indexOf(`.${cls}{`);
    return at < 0 ? "" : css.slice(at, css.indexOf("}", at) + 1);
  }).join("");
}

/** The background token on an element, e.g. "bg.muted", or null when it has none. */
export function fillOf(el: Element | null): string | null {
  const hit = ruleOf(el).match(/background:var\(--chakra-colors-([a-z-]+)\)/);
  return hit?.[1]?.replace("-", ".") ?? null;
}
