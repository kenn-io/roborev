package git

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"slices"
	"sort"
	"strings"
)

// textconvPolicy describes which configured Git diff.<driver>.textconv drivers
// are safe pure text-encoding conversions (such as iconv for UTF-16) and
// whether any other textconv driver is configured.
type textconvPolicy struct {
	safeDrivers []string
	hasUnsafe   bool
}

func resolveTextconvPolicy(ctx context.Context, repoPath string) (textconvPolicy, error) {
	cmd := newGitCmdContext(ctx, "config", "--null", "--get-regexp", `^diff\..*\.textconv$`)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return textconvPolicy{}, err
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
			return textconvPolicy{}, nil
		}
		// On unexpected config errors, fail closed to --no-textconv.
		return textconvPolicy{hasUnsafe: true}, nil
	}

	drivers := make(map[string]string)
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		keyBytes, valBytes, ok := bytes.Cut(entry, []byte{'\n'})
		if !ok {
			continue
		}
		key := string(keyBytes)
		driver, ok := strings.CutPrefix(key, "diff.")
		if !ok {
			continue
		}
		driver, ok = strings.CutSuffix(driver, ".textconv")
		if !ok || driver == "" {
			continue
		}
		drivers[driver] = string(valBytes)
	}

	var policy textconvPolicy
	for driver, command := range drivers {
		if isSafeTextconvDriverName(driver) && isSafeTextconvCommand(command) {
			policy.safeDrivers = append(policy.safeDrivers, driver)
		} else {
			policy.hasUnsafe = true
		}
	}
	sort.Strings(policy.safeDrivers)
	return policy, nil
}

func isSafeTextconvDriverName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// isSafeTextconvCommand reports whether command is a direct, shell-free
// invocation of a pure character-encoding converter (iconv, uconv, or nkf)
// with conversion-only flags. Decrypting drivers (such as sops, git-crypt,
// gpg, age), arbitrary commands, pipelines, and output-file flags are rejected.
func isSafeTextconvCommand(command string) bool {
	tokens, ok := splitSafeTextconvArgs(command)
	if !ok || len(tokens) == 0 {
		return false
	}
	bin := strings.ToLower(baseNameAnySlash(tokens[0]))
	bin = strings.TrimSuffix(bin, ".exe")
	args := tokens[1:]

	switch bin {
	case "iconv":
		return validateIconvArgs(args)
	case "uconv":
		return validateUconvArgs(args)
	case "nkf":
		return validateNkfArgs(args)
	default:
		return false
	}
}

func baseNameAnySlash(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// splitSafeTextconvArgs splits a simple command string into argv tokens while
// rejecting shell metacharacters, command chaining, redirection, globs, and
// variable or command expansion.
func splitSafeTextconvArgs(raw string) ([]string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var tokens []string
	var cur strings.Builder
	inToken := false
	quote := byte(0)

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f {
			return nil, false
		}
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if quote == '"' && (c == '$' || c == '`' || c == '\\' || c == '!') {
				return nil, false
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'', '"':
			quote = c
			inToken = true
		case ';', '|', '&', '<', '>', '(', ')', '`', '$', '*', '?', '[', ']', '{', '}', '~', '!', '#', '\\':
			return nil, false
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, len(tokens) > 0
}

func validateIconvArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch tok {
		case "-f", "--from-code", "-t", "--to-code":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return false
			}
			i++
		case "-c", "-s", "--silent":
		case "--":
			if i != len(args)-1 {
				return false
			}
		default:
			switch {
			case hasNonEmptyFlagValue(tok, "--from-code="),
				hasNonEmptyFlagValue(tok, "--to-code="),
				strings.HasPrefix(tok, "--unicode-subst="),
				strings.HasPrefix(tok, "--byte-subst="),
				strings.HasPrefix(tok, "--widechar-subst="):
			case (strings.HasPrefix(tok, "-f") || strings.HasPrefix(tok, "-t")) && len(tok) > 2:
			default:
				return false
			}
		}
	}
	return true
}

func validateUconvArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch tok {
		case "-f", "--from-code", "-t", "--to-code", "--from-callback", "--to-callback":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return false
			}
			i++
		case "-c", "--add-signature", "--remove-signature", "--fallback", "--no-fallback":
		case "--":
			if i != len(args)-1 {
				return false
			}
		default:
			switch {
			case hasNonEmptyFlagValue(tok, "--from-code="),
				hasNonEmptyFlagValue(tok, "--to-code="),
				hasNonEmptyFlagValue(tok, "--from-callback="),
				hasNonEmptyFlagValue(tok, "--to-callback="):
			default:
				return false
			}
		}
	}
	return true
}

func validateNkfArgs(args []string) bool {
	for i, tok := range args {
		switch tok {
		case "-w", "-w8", "-w80", "-w16", "-w16B", "-w16B0", "-w16L", "-w16L0", "-w32",
			"-W", "-W8", "-W16", "-W16B", "-W16L",
			"-s", "-S", "-e", "-E", "-j", "-J",
			"-Lu", "-Lw", "-Lm", "-d", "-c", "-x", "-Z":
		case "--":
			if i != len(args)-1 {
				return false
			}
		default:
			if !hasNonEmptyFlagValue(tok, "--ic=") && !hasNonEmptyFlagValue(tok, "--oc=") {
				return false
			}
		}
	}
	return true
}

func hasNonEmptyFlagValue(tok, prefix string) bool {
	val, ok := strings.CutPrefix(tok, prefix)
	return ok && val != ""
}

// runReviewDiffWithPolicy runs a review diff command while honoring only safe
// text-encoding textconv drivers. Unsafe or decrypting drivers never execute.
// If a safe driver exits 128 on an unrecognized file, it retries with
// --no-textconv so Git reports the file as binary instead of failing the diff.
func runReviewDiffWithPolicy(
	ctx context.Context,
	repoPath string,
	args []string,
	run func(args []string) ([]byte, error),
) ([]byte, error) {
	policy, err := resolveTextconvPolicy(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	runWithFallback := func(cmdArgs []string) ([]byte, error) {
		out, err := run(slices.Concat(cmdArgs[:1], []string{"--textconv"}, cmdArgs[1:]))
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 128 {
			return run(slices.Concat(cmdArgs[:1], []string{"--no-textconv"}, cmdArgs[1:]))
		}
		return out, err
	}

	if len(policy.safeDrivers) == 0 {
		return run(slices.Concat(args[:1], []string{"--no-textconv"}, args[1:]))
	}
	if !policy.hasUnsafe {
		return runWithFallback(args)
	}

	// Both safe and unsafe textconv drivers are configured: diff non-safe files
	// with --no-textconv and safe-driver files with --textconv.
	head, pathspecs := splitPathspecs(args)

	nonSafePathspecs := make([]string, 0, len(pathspecs)+1+len(policy.safeDrivers))
	if len(pathspecs) == 0 {
		nonSafePathspecs = append(nonSafePathspecs, ".")
	} else {
		nonSafePathspecs = append(nonSafePathspecs, pathspecs...)
	}
	for _, d := range policy.safeDrivers {
		nonSafePathspecs = append(nonSafePathspecs, ":(exclude,attr:diff="+d+")")
	}
	nonSafeArgs := slices.Concat(head[:1], []string{"--no-textconv"}, head[1:], []string{"--"}, nonSafePathspecs)
	nonSafeOut, err := run(nonSafeArgs)
	if err != nil {
		return nil, err
	}

	safePathspecs := buildSafeDriverPathspecs(pathspecs, policy.safeDrivers)
	safeArgs := slices.Concat(head, []string{"--"}, safePathspecs)
	safeOut, err := runWithFallback(safeArgs)
	if err != nil {
		return nil, err
	}

	if len(nonSafeOut) == 0 {
		return safeOut, nil
	}
	if len(safeOut) == 0 {
		return nonSafeOut, nil
	}
	return append(nonSafeOut, safeOut...), nil
}

func splitPathspecs(args []string) (head, pathspecs []string) {
	if idx := slices.Index(args, "--"); idx >= 0 {
		return args[:idx], args[idx+1:]
	}
	return args, nil
}

func buildSafeDriverPathspecs(pathspecs, safeDrivers []string) []string {
	var positives, excludes []string
	for _, p := range pathspecs {
		if strings.HasPrefix(p, ":(exclude") || strings.HasPrefix(p, ":!") {
			excludes = append(excludes, p)
		} else {
			positives = append(positives, p)
		}
	}
	if len(positives) == 0 {
		positives = []string{"."}
	}
	out := make([]string, 0, len(positives)*len(safeDrivers)+len(excludes))
	for _, p := range positives {
		for _, d := range safeDrivers {
			if p == "." {
				out = append(out, ":(attr:diff="+d+")")
			} else {
				out = append(out, ":(attr:diff="+d+")"+p)
			}
		}
	}
	return append(out, excludes...)
}
