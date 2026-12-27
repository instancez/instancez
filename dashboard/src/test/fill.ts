/** The CSS Chakra emitted for an element's classes. */
export function ruleOf(el: Element): string {
  const css = Array.from(document.querySelectorAll("style"), (s) => s.textContent).join("\n");
  return Array.from(el.classList, (cls) => css.match(new RegExp(`\\.${cls}\\{[^}]*\\}`))?.[0] ?? "").join("");
}

/** The background token on an element, e.g. "bg.muted", or null when it has none. */
export function fillOf(el: Element): string | null {
  const hit = ruleOf(el).match(/background:var\(--chakra-colors-([a-z-]+)\)/);
  return hit?.[1]?.replace("-", ".") ?? null;
}
