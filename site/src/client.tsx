import "@fontsource/dm-mono/latin-400.css";
import "@fontsource/dm-sans/latin-400.css";
import "@fontsource/dm-sans/latin-600.css";
import "@fontsource/instrument-serif/latin-400.css";
import "@fontsource/instrument-serif/latin-400-italic.css";
import "./site.css";
import { hydrateRoot } from "react-dom/client";
import { component } from "./islands";

for (const el of document.querySelectorAll<HTMLElement>("[data-island]")) {
  const C = component(el.dataset.island!);
  hydrateRoot(el, <C {...JSON.parse(el.dataset.props!)} />, { identifierPrefix: el.dataset.prefix });
}

document.addEventListener("click", async (e) => {
  const button = (e.target as Element).closest<HTMLButtonElement>("[data-copy]");
  if (!button) return;
  const code = button.parentElement!.querySelector("code")!;
  try {
    await navigator.clipboard.writeText(code.textContent ?? "");
    button.textContent = "Copied";
  } catch {
    getSelection()?.selectAllChildren(code);
    button.textContent = "Selected";
  }
  setTimeout(() => (button.textContent = "Copy"), 1500);
});
