package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/atomicfile"
)

// Official agy settings path. agy reads saved permissions from
// ~/.gemini/antigravity-cli/settings.json.
// See https://antigravity.google/docs/cli/permissions/
func defaultAntigravitySettingsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
}

// antigravitySettingsPathForTest, when set, redirects settings writes away
// from the developer's real ~/.gemini tree (agent tests do not isolate HOME).
var antigravitySettingsPathForTest func() string

func antigravitySettingsPath() string {
	if antigravitySettingsPathForTest != nil {
		return antigravitySettingsPathForTest()
	}
	return defaultAntigravitySettingsPath()
}

// antigravitySessionDenyPermissions blocks every tool that can change state in
// a non-agentic run. agy ranks deny over ask over allow, so these also override
// allow rules the user saved. All shell commands are denied because command()
// rules match by prefix: allowing command(cat) also allows "cat a > b".
var antigravitySessionDenyPermissions = []string{
	"command(*)",
	"write_file(*)",
	"execute_url(*)",
	"mcp(*)",
}

// antigravitySessionSettings returns the --settings value for one non-agentic
// run: the permissions saved at settingsPath plus the review rules. agy uses
// the given permissions object in place of the saved one, so the user's own
// deny and ask rules must be carried over. The saved file is never written.
func antigravitySessionSettings(settingsPath string) (string, error) {
	doc := map[string]any{}
	if settingsPath != "" {
		var err error
		if doc, err = readAntigravitySettings(settingsPath); err != nil {
			return "", err
		}
	}
	permissions, err := settingsObject(doc, "permissions")
	if err != nil {
		return "", fmt.Errorf("%s: %w", settingsPath, err)
	}
	for key, rules := range map[string][]string{
		"allow": {"read_file(*)"},
		"deny":  antigravitySessionDenyPermissions,
	} {
		merged, _, err := mergePermissionList(permissions[key], rules)
		if err != nil {
			return "", fmt.Errorf("%s permissions.%s: %w", settingsPath, key, err)
		}
		permissions[key] = merged
	}
	data, err := json.Marshal(map[string]any{"permissions": permissions}, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode agy session settings: %w", err)
	}
	return string(data), nil
}

// antigravityReviewAllowPermissions are merged into the saved settings file for
// agy versions without session settings.
// Inspect commands reviews run (pwd/wc/ls/...) must be allowlisted. In
// headless print mode, unconfigured command() actions default to Ask and
// are soft-denied or hard-fail with "permission check failed for command".
var antigravityReviewAllowPermissions = []string{
	"read_file(*)",
	"command(pwd)",
	"command(wc)",
	"command(ls)",
	"command(cat)",
	"command(head)",
	"command(tail)",
	"command(stat)",
	"command(file)",
}

var antigravitySettingsGate = make(chan struct{}, 1)

const antigravitySettingsLockRetryDelay = 10 * time.Millisecond

// ensureAntigravityReviewPermissions merges the allow-rules non-agentic
// reviews need into settings.json. Existing keys and allow entries are
// preserved; only missing allow strings are appended. Invalid JSON is
// left untouched.
func ensureAntigravityReviewPermissions(ctx context.Context, settingsPath string) (err error) {
	if settingsPath == "" {
		return nil
	}

	select {
	case antigravitySettingsGate <- struct{}{}:
		defer func() { <-antigravitySettingsGate }()
	case <-ctx.Done():
		return fmt.Errorf("acquire settings lock: %w", ctx.Err())
	}

	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return fmt.Errorf("prepare %s: %w", settingsPath, err)
	}
	lockPath := settingsPath + ".lock"
	lock := flock.New(lockPath, flock.SetPermissions(0o600))
	locked, err := lock.TryLockContext(ctx, antigravitySettingsLockRetryDelay)
	if err != nil {
		_ = lock.Close()
		return fmt.Errorf("lock %s: %w", lockPath, err)
	}
	if !locked {
		_ = lock.Close()
		return fmt.Errorf("lock %s: %w", lockPath, ctx.Err())
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock %s: %w", lockPath, unlockErr))
		}
		if closeErr := lock.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", lockPath, closeErr))
		}
	}()

	doc, err := readAntigravitySettings(settingsPath)
	if err != nil {
		return err
	}

	permissions, err := settingsObject(doc, "permissions")
	if err != nil {
		return fmt.Errorf("%s: %w", settingsPath, err)
	}
	doc["permissions"] = permissions

	allow, changed, err := mergePermissionList(permissions["allow"], antigravityReviewAllowPermissions)
	if err != nil {
		return fmt.Errorf("%s permissions.allow: %w", settingsPath, err)
	}
	if !changed && fileExists(settingsPath) {
		return nil
	}
	permissions["allow"] = allow

	if err := writeSettingsJSON(settingsPath, doc); err != nil {
		return fmt.Errorf("write %s: %w", settingsPath, err)
	}
	return nil
}

// readAntigravitySettings decodes the settings file, keeping numbers verbatim.
// A missing or empty file is an empty object.
func readAntigravitySettings(settingsPath string) (map[string]any, error) {
	doc := map[string]any{}
	raw, err := os.ReadFile(settingsPath)
	// agy accepts the byte order mark that some Windows editors add.
	raw = bytes.TrimPrefix(raw, []byte("\ufeff"))
	switch {
	case err == nil:
		// Trim only JSON whitespace so other space characters fail validation.
		if trimmed := bytes.Trim(raw, " \t\r\n"); len(trimmed) > 0 {
			decoder := jsontext.NewDecoder(bytes.NewReader(raw))
			if err := json.UnmarshalDecode(decoder, &doc, json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, value *any) error {
				if dec.PeekKind() != '0' {
					return errors.ErrUnsupported
				}
				raw, err := dec.ReadValue()
				*value = raw.Clone()
				return err
			}))); err != nil {
				return nil, fmt.Errorf("parse %s: %w", settingsPath, err)
			}
			if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
				if err == nil {
					err = errors.New("multiple JSON values")
				}
				return nil, fmt.Errorf("parse %s: %w", settingsPath, err)
			}
			if doc == nil {
				doc = map[string]any{}
			}
		}
	case os.IsNotExist(err):
		return doc, nil
	default:
		return nil, fmt.Errorf("read %s: %w", settingsPath, err)
	}
	return doc, nil
}

func ensureAntigravityReviewSettings(ctx context.Context) error {
	path := antigravitySettingsPath()
	if path == "" {
		log.Printf("antigravity: skipping settings merge; cannot resolve home directory")
		return nil
	}
	if err := ensureAntigravityReviewPermissions(ctx, path); err != nil {
		log.Printf("antigravity: could not merge review permissions into %s: %v", path, err)
		return err
	}
	return nil
}

func settingsObject(doc map[string]any, key string) (map[string]any, error) {
	raw, ok := doc[key]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a JSON object", key)
	}
	return obj, nil
}

func mergePermissionList(existing any, needed []string) (merged []any, changed bool, err error) {
	switch v := existing.(type) {
	case nil:
		merged = nil
	case []any:
		merged = append([]any(nil), v...)
	default:
		return nil, false, fmt.Errorf("not a JSON array")
	}

	have := make(map[string]struct{}, len(merged))
	for _, item := range merged {
		s, ok := item.(string)
		if !ok {
			continue
		}
		have[s] = struct{}{}
	}
	for _, rule := range needed {
		if _, ok := have[rule]; ok {
			continue
		}
		merged = append(merged, rule)
		have[rule] = struct{}{}
		changed = true
	}
	if existing == nil {
		changed = true
	}
	return merged, changed, nil
}

func writeSettingsJSON(path string, doc map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(doc, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(
		path,
		append(data, '\n'),
		atomicfile.WithFollowLink(),
		atomicfile.WithPreserveMode(),
		atomicfile.WithCreatePerm(0o644),
	)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
