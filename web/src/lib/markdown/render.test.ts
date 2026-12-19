import { describe, expect, it } from "vitest";
import { renderMarkdown, renderMarkdownSync } from "@kenn-io/roborev-ui";

describe("Roborev markdown rendering", () => {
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
