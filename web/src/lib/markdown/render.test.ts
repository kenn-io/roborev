import { render } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import {
  ReviewContent,
  renderMarkdown,
  renderMarkdownSync,
  reviewMarkdownRenderer,
} from "@kenn-io/roborev-ui";

describe("Roborev markdown rendering", () => {
  it("shows the current review while highlighting loads", async () => {
    const first = Promise.withResolvers<string>();
    const second = Promise.withResolvers<string>();
    const highlight = vi
      .spyOn(reviewMarkdownRenderer, "render")
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise);
    try {
      const view = render(ReviewContent, { output: "**first**" });
      expect(view.getByText("first")).toBeVisible();
      first.resolve("<p>highlighted first</p>");
      await view.findByText("highlighted first");

      await view.rerender({ output: "**second**" });
      expect(view.queryByText("highlighted first")).toBeNull();
      expect(view.getByText("second")).toBeVisible();
      second.resolve("<p>highlighted second</p>");
      await view.findByText("highlighted second");
      expect(view.queryByText("second")).toBeNull();
    } finally {
      highlight.mockRestore();
    }
  });

  it("keeps the aspect ratio of wide images with explicit dimensions", async () => {
    const view = render(ReviewContent, {
      output: '<img src="/screen.png" width="1200" height="600" alt="Screen">',
    });
    const image = await view.findByAltText("Screen");
    expect(image).toHaveAttribute("height", "600");
    // jsdom omits the presentational hint a browser derives from height.
    const hint = document.createElement("style");
    hint.textContent = ':where(img[height="600"]) { height: 600px; }';
    view.container.append(hint);
    expect(getComputedStyle(image).height).toBe("auto");
  });

  it("renders mermaid fences as mermaid diagram targets", async () => {
    const html = await renderMarkdown("```mermaid\ngraph TD\n  A --> B\n```");

    expect(html).toContain('<pre class="mermaid">graph TD\n  A --&gt; B</pre>');
    expect(html).not.toContain("language-mermaid");
  });

  it("highlights fenced code blocks with Shiki and strips forged or raw styles", async () => {
    const html = await renderMarkdown(
      [
        '<span style="position:fixed;color:red">raw</span>',
        '<pre class="shiki" style="--shiki-light:#000000;--shiki-dark:#000000">',
        '<span style="--shiki-light:#000000;--shiki-dark:#000000">forged</span>',
        "</pre>",
        "<svg><style>body { display: none }</style><text>Review output</text></svg>",
        "",
        "```ts",
        'const value: string = "ok";',
        "```",
      ].join("\n"),
    );

    expect(html).toContain("<span>raw</span>");
    expect(html).not.toContain("position:fixed");
    expect(html).not.toContain("<style");
    expect(html).not.toContain("--shiki-light:#000000");
    expect(html).toContain(
      '<pre class="shiki shiki-themes github-light-default github-dark-default"',
    );
    expect(html).toContain("--shiki-light:");
    expect(html).toContain("--shiki-dark:");
  });

  it("isolates targeted links and restricts image sources", async () => {
    const html = await renderMarkdown(
      [
        '<a href="https://example.com/review" target="_blank">details</a>',
        "![diagram](https://example.com/diagram.png)",
        "![pixel](data:image/png;base64,iVBORw0KGgo=)",
        "![html](data:text/html;base64,PHNjcmlwdD4=)",
        "![bad](javascript:alert(1))",
      ].join("\n\n"),
    );

    expect(html).toContain('target="_blank"');
    expect(html).toContain('rel="noopener noreferrer"');
    expect(html).toContain('src="https://example.com/diagram.png"');
    expect(html).toContain('src="data:image/png;base64,iVBORw0KGgo="');
    expect(html).not.toContain("data:text/html");
    expect(html).not.toContain("javascript:");
  });

  it("keeps details blocks, unknown fence fallbacks, and synchronous rendering", async () => {
    const details = await renderMarkdown(
      "<details open>\n\n<summary>Tips</summary>\n\n```not-a-real-language\n<script>alert(1)</script>\n```\n\n</details>",
    );

    expect(details).toContain("<details");
    expect(details).toContain("<summary>Tips</summary>");
    expect(details).toContain("&lt;script&gt;alert(1)&lt;/script&gt;");
    expect(details).not.toContain("<script>");
    expect(renderMarkdownSync("**review**")).toContain(
      "<strong>review</strong>",
    );
  });
});
