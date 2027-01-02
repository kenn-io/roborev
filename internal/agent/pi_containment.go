package agent

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/pathresolve"
)

// piContainmentExtensionTemplate is a zero-dependency Node ESM extension loaded
// via `pi --extension <path>` for non-agentic review runs. It hooks Pi's
// `tool_call` event for read-only file tools (`read`, `grep`, `find`, `ls`)
// and blocks any path that resolves outside the canonical review checkout
// root — including `..`, `~`, absolute paths, `file://` URLs, Unicode spelling
// variants that Pi's `readCandidates` tries, and symlinks targeting outside
// the checkout.
const piContainmentExtensionTemplate = `import { lstatSync, realpathSync, statSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = %s;
const CONFINED_TOOLS = new Set(["read", "grep", "find", "ls"]);
const IS_WIN = process.platform === "win32";
const IS_MAC = process.platform === "darwin";
const UNICODE_SPACES = /[\u00A0\u2000-\u200A\u202F\u205F\u3000]/g;
const NARROW_NO_BREAK_SPACE = "\u202F";

function comparisonKey(p) {
	const resolved = path.resolve(p);
	return IS_WIN ? resolved.toLowerCase() : resolved;
}

const ROOT_KEY = comparisonKey(ROOT);

function isWithinRoot(target) {
	const targetKey = comparisonKey(target);
	if (targetKey === ROOT_KEY) return true;
	const rel = path.relative(ROOT_KEY, targetKey);
	if (rel !== "" && rel !== ".." && !rel.startsWith(".." + path.sep) && !path.isAbsolute(rel)) return true;
	return IS_MAC && hasRootAncestor(target);
}

// macOS can open several spellings of a name as the same file, and realpathSync
// keeps the spelling it was given. The rules differ between filesystems, so
// compare the folders themselves instead of normalizing their names.
function hasRootAncestor(target) {
	const root = statSync(ROOT, { bigint: true });
	let cur = path.resolve(target);
	for (;;) {
		const info = statSync(cur, { bigint: true, throwIfNoEntry: false });
		if (info && info.dev === root.dev && info.ino === root.ino) return true;
		const parent = path.dirname(cur);
		if (parent === cur) return false;
		cur = parent;
	}
}

function normalizeWinShellPath(p) {
	if (!p.startsWith("/") || p.startsWith("//") || p.includes("\\")) return p;
	const m = p.match(/^\/(?:mnt\/|cygdrive\/)?([a-z])(?:\/(.*))?$/i);
	if (!m) return p;
	return m[1].toUpperCase() + ":\\" + (m[2] ? m[2].replaceAll("/", "\\") : "");
}

function variants(p) {
	const nfd = p.normalize("NFD");
	return [
		p,
		p.replace(/ (AM|PM)\./gi, NARROW_NO_BREAK_SPACE + "$1."),
		nfd,
		p.replace(/'/g, "\u2019"),
		nfd.replace(/'/g, "\u2019"),
	];
}

function forms(p) {
	return [...variants(p), ...variants(p.replace(UNICODE_SPACES, " "))];
}

function urlForms(href) {
	let url;
	let names;
	try {
		url = new URL(href);
		names = url.pathname.split("/").map((n) => forms(decodeURIComponent(n)));
	} catch {
		return [];
	}
	const out = new Set();
	for (let i = 1; i < names[0].length; i++) {
		if (names.every((n) => n[i] === n[0])) continue;
		const varied = new URL(url);
		varied.pathname = names.map((n) => encodeURIComponent(n[i]).replace(/%%3A/gi, ":")).join("/");
		out.add(varied.href);
	}
	return [...out];
}

function primarySpellings(raw) {
	// Older Pi releases (e.g. 1.0.4) strip a leading "@" before expanding paths,
	// whereas newer releases treat "@" literally. Check both the literal path and
	// the "@"-stripped form(s) unconditionally so "@/etc/passwd" or "@../secret"
	// cannot bypass containment on older Pi while legitimate "@scoped/..." paths
	// inside the checkout remain allowed.
	const primaries = [raw];
	if (raw.startsWith("@")) {
		const once = raw.slice(1);
		if (once !== "") primaries.push(once);
		const all = raw.replace(/^@+/, "");
		if (all !== "" && all !== once) primaries.push(all);
	}
	return primaries;
}

function candidateSpellings(raw) {
	const primaries = primarySpellings(raw);
	const mandatory = new Set(primaries);
	const ordered = [...primaries];
	for (const p of primaries) {
		const extra = p.startsWith("file://") ? urlForms(p) : forms(p);
		for (const v of extra) {
			if (!ordered.includes(v)) ordered.push(v);
		}
	}
	return { ordered, mandatory };
}

function resolveSpelling(spelling, baseDir) {
	let s = spelling;
	if (IS_WIN) s = normalizeWinShellPath(s);
	if (s === "~") {
		s = homedir();
	} else if (s.startsWith("~/") || (IS_WIN && s.startsWith("~\\"))) {
		s = path.join(homedir(), s.slice(2));
	} else if (/^file:\/\//i.test(s)) {
		s = fileURLToPath(s);
	}
	return path.isAbsolute(s) ? path.resolve(s) : path.resolve(baseDir, s);
}

// Resolve symlinks on target or its nearest existing ancestor so both
// existing files and non-existent paths through symlinked parents are checked.
function realpathNearest(target) {
	try {
		return { real: realpathSync(target), exists: true };
	} catch {
		// Walk up to nearest existing ancestor.
	}
	const tail = [];
	let cur = path.resolve(target);
	for (;;) {
		const parent = path.dirname(cur);
		if (parent === cur) {
			return { real: path.resolve(cur, ...tail.reverse()), exists: false };
		}
		tail.push(path.basename(cur));
		cur = parent;
		try {
			const realBase = realpathSync(cur);
			return { real: path.resolve(realBase, ...tail.reverse()), exists: false };
		} catch {
			// Keep walking up.
		}
	}
}

export default function roborevCheckoutContainment(pi) {
	pi.on("tool_call", (event, ctx) => {
		try {
			const toolName = event?.toolName;
			if (!CONFINED_TOOLS.has(toolName)) return;

			const cwdRaw = (ctx && typeof ctx.cwd === "string" && ctx.cwd) ? ctx.cwd : process.cwd();
			const realCwd = realpathSync(cwdRaw);
			if (!isWithinRoot(realCwd)) {
				return { block: true, reason: "Access denied: working directory resolves outside the review checkout." };
			}

			const input = event?.input;
			const rawPath = input?.path;
			if (rawPath === undefined || rawPath === "") {
				if (toolName === "read") {
					return { block: true, reason: "Access denied: read requires a path inside the review checkout." };
				}
				return;
			}
			if (typeof rawPath !== "string" || rawPath.includes("\0")) {
				return { block: true, reason: "Access denied: invalid path." };
			}

			const { ordered: spellings, mandatory } = candidateSpellings(rawPath);
			for (let i = 0; i < spellings.length; i++) {
				const abs = resolveSpelling(spellings[i], realCwd);
				const { real, exists } = realpathNearest(abs);
				let isSymlink = false;
				try {
					isSymlink = lstatSync(abs).isSymbolicLink();
				} catch {
					// Entry does not exist under this spelling.
				}
				// Always verify primary paths (literal and "@"-stripped forms).
				// Variant spellings (NFD, curly apostrophe, narrow no-break space)
				// are only openable by Pi's readCandidates when they actually exist
				// on disk; skipping nonexistent variants avoids false rejections on
				// absolute paths inside checkouts whose names contain accents or
				// apostrophes.
				if (mandatory.has(spellings[i]) || exists || isSymlink) {
					if (!isWithinRoot(real)) {
						return { block: true, reason: "Access denied: path resolves outside the review checkout." };
					}
					if (isSymlink && !exists) {
						return { block: true, reason: "Access denied: unresolved symlink." };
					}
				}
			}
		} catch {
			return { block: true, reason: "Access denied: could not verify path inside the review checkout." };
		}
	});
}
`

// writePiContainmentExtension writes a temporary Pi extension confining
// read/grep/find/ls tool paths to repoPath and returns its path and cleanup.
func writePiContainmentExtension(repoPath string) (string, func(), error) {
	absRoot, err := filepath.Abs(repoPath)
	if err != nil {
		return "", nil, fmt.Errorf("resolve pi containment root: %w", err)
	}
	realRoot, err := pathresolve.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = filepath.Clean(absRoot)
	}
	encodedRoot, err := json.Marshal(realRoot)
	if err != nil {
		return "", nil, fmt.Errorf("encode pi containment root: %w", err)
	}
	dir, err := os.MkdirTemp("", "roborev-pi-contain-*")
	if err != nil {
		return "", nil, fmt.Errorf("create pi containment dir: %w", err)
	}
	extPath := filepath.Join(dir, "contain.mjs")
	source := fmt.Sprintf(piContainmentExtensionTemplate, string(encodedRoot))
	if err := os.WriteFile(extPath, []byte(source), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("write pi containment extension: %w", err)
	}
	return extPath, func() { _ = os.RemoveAll(dir) }, nil
}
