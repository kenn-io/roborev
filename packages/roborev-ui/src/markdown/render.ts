import {
  createMarkdownRenderer,
  type MarkdownRenderer,
} from "@kenn-io/kit-ui/utils/markdown";
import { mermaidCodeFence } from "@kenn-io/kit-ui/utils/markdown-mermaid";

const SAFE_DATA_IMAGE_URL =
  /^data:image\/(?:avif|gif|jpeg|png|svg\+xml|webp);/i;

function isAllowedImageSource(source: string): string | null {
  const trimmed = source.trim();
  if (SAFE_DATA_IMAGE_URL.test(trimmed)) return trimmed;
  try {
    const url = new URL(trimmed, globalThis.location.origin);
    if (url.protocol === "http:" || url.protocol === "https:") {
      return url.origin === globalThis.location.origin
        ? url.pathname + url.search + url.hash
        : url.toString();
    }
  } catch {
    // Invalid image sources are stripped below.
  }
  return null;
}

function sanitizeImageSources(html: string): string {
  if (!html.includes("<img")) return html;
  const template = document.createElement("template");
  template.innerHTML = html;
  for (const image of template.content.querySelectorAll("img[src]")) {
    const safe = isAllowedImageSource(image.getAttribute("src") ?? "");
    if (safe === null) image.removeAttribute("src");
    else image.setAttribute("src", safe);
  }
  return template.innerHTML;
}

const baseRenderer = createMarkdownRenderer({ codeFence: mermaidCodeFence });

export const reviewMarkdownRenderer: MarkdownRenderer = {
  async render(raw: string): Promise<string> {
    return sanitizeImageSources(await baseRenderer.render(raw));
  },
  renderSync(raw: string): string {
    return sanitizeImageSources(baseRenderer.renderSync(raw));
  },
};

export function renderMarkdown(raw: string): Promise<string> {
  return reviewMarkdownRenderer.render(raw);
}

export function renderMarkdownSync(raw: string): string {
  return reviewMarkdownRenderer.renderSync(raw);
}
