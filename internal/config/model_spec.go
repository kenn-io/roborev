package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalidModelSpec indicates a malformed or credential-bearing model or
// proxy URL specification.
var ErrInvalidModelSpec = errors.New("invalid model spec")

// ParseClaudeModelSpec parses a Claude Code model specification of the form
// "<model>" or "<model>@http(s)://<host>[:port][/path]". All returned errors
// wrap ErrInvalidModelSpec and redact embedded proxy URL credentials.
func ParseClaudeModelSpec(spec string) (model, baseURL string, err error) {
	if strings.HasPrefix(spec, "@http://") || strings.HasPrefix(spec, "@https://") {
		if err := ValidateProxyURL(spec[1:]); err != nil {
			return "", "", err
		}
		safe := RedactProxyURL(spec[1:])
		return "", "", fmt.Errorf("%w: %q has proxy URL but no model; use '<model>@%s'", ErrInvalidModelSpec, "@"+safe, safe)
	}
	if strings.HasPrefix(spec, "http://") || strings.HasPrefix(spec, "https://") {
		if err := ValidateProxyURL(spec); err != nil {
			return "", "", err
		}
		safe := RedactProxyURL(spec)
		return "", "", fmt.Errorf("%w: %q is a bare proxy URL; use '<model>@%s'", ErrInvalidModelSpec, safe, safe)
	}
	if strings.HasPrefix(spec, "@") {
		return "", "", fmt.Errorf("%w: %q starts with '@'; model name must come before the '@<base_url>' suffix", ErrInvalidModelSpec, RedactProxyURL(spec))
	}
	for i := 1; i < len(spec); i++ {
		if spec[i] != '@' {
			continue
		}
		suffix := spec[i+1:]
		if strings.HasPrefix(suffix, "http://") || strings.HasPrefix(suffix, "https://") {
			if err := ValidateProxyURL(suffix); err != nil {
				return "", "", err
			}
			model := spec[:i]
			if strings.Contains(model, "://") {
				return "", "", fmt.Errorf("%w: %q has URL-like substring in model component %q; only one '@<base_url>' suffix is allowed", ErrInvalidModelSpec, RedactProxyURL(spec), RedactProxyURL(model))
			}
			return model, suffix, nil
		}
	}
	if strings.HasSuffix(spec, "@") {
		return "", "", fmt.Errorf("%w: %q has trailing '@' — remove it or append a proxy URL as '<model>@http(s)://<host>'", ErrInvalidModelSpec, RedactProxyURL(spec))
	}
	return spec, "", nil
}

// ValidateModelSpec rejects malformed or credential-bearing proxy URLs in a
// model specification. For Claude Code ("claude" / "claude-code"), full
// model@proxy syntax is validated; for any other (or unspecified) agent, any
// proxy URL or bare HTTP(S) URL is still validated so credentials cannot be
// stored in config or SQLite.
func ValidateModelSpec(agentName, spec string) error {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	lowerAgent := strings.ToLower(strings.TrimSpace(agentName))
	if lowerAgent == "claude" || lowerAgent == "claude-code" ||
		strings.Contains(spec, "@http://") ||
		strings.Contains(spec, "@https://") ||
		strings.HasPrefix(spec, "http://") ||
		strings.HasPrefix(spec, "https://") {
		_, _, err := ParseClaudeModelSpec(spec)
		return err
	}
	return nil
}

// RedactProxyURL removes embedded credentials before formatting a proxy URL in
// error messages.
func RedactProxyURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User("REDACTED")
		return u.String()
	}
	if schemeEnd := strings.Index(raw, "://"); schemeEnd >= 0 {
		rest := raw[schemeEnd+3:]
		end := strings.IndexAny(rest, "/?#")
		authority := rest
		if end >= 0 {
			authority = rest[:end]
		}
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			return raw[:schemeEnd+3] + "REDACTED@" + rest[at+1:]
		}
	}
	return raw
}

// ValidateProxyURL rejects proxy URLs that embed credentials, contain URL
// fragments, lack a host, or use plain http:// with a non-loopback host.
func ValidateProxyURL(raw string) error {
	safe := RedactProxyURL(raw)
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			return fmt.Errorf("%w: invalid proxy URL %q: %w", ErrInvalidModelSpec, safe, uerr.Err)
		}
		return fmt.Errorf("%w: invalid proxy URL %q: %w", ErrInvalidModelSpec, safe, err)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: proxy URL %q has no host", ErrInvalidModelSpec, safe)
	}
	if u.User != nil {
		return fmt.Errorf("%w: proxy URL must not embed credentials; set ROBOREV_CLAUDE_PROXY_TOKEN instead", ErrInvalidModelSpec)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%w: proxy URL %q must not contain a fragment", ErrInvalidModelSpec, safe)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%w: proxy URL %q uses http:// with a non-loopback host; use https:// or a loopback address", ErrInvalidModelSpec, safe)
	}
	return nil
}

type namedModelSpec struct {
	key   string
	agent string
	model string
}

func validateNamedModelSpecs(specs ...namedModelSpec) error {
	for _, s := range specs {
		if err := ValidateModelSpec(s.agent, s.model); err != nil {
			return fmt.Errorf("%s: %w", s.key, err)
		}
	}
	return nil
}

func (c *Config) validateModelSpecs() error {
	specs := []namedModelSpec{
		{"default_model", c.DefaultAgent, c.DefaultModel},
		{"default_backup_model", c.DefaultBackupAgent, c.DefaultBackupModel},
		{"analyze_model", c.AnalyzeAgent, c.AnalyzeModel},
		{"classify_model", c.ClassifyAgent, c.ClassifyModel},
		{"classify_backup_model", c.ClassifyBackupAgent, c.ClassifyBackupModel},
		{"review_backup_model", c.ReviewBackupAgent, c.ReviewBackupModel},
		{"refine_backup_model", c.RefineBackupAgent, c.RefineBackupModel},
		{"fix_backup_model", c.FixBackupAgent, c.FixBackupModel},
		{"security_backup_model", c.SecurityBackupAgent, c.SecurityBackupModel},
		{"design_backup_model", c.DesignBackupAgent, c.DesignBackupModel},
		{"ci.model", "", c.CI.Model},
		{"ci.synthesis_model", c.CI.SynthesisAgent, c.CI.SynthesisModel},
		{"ci.check_model", "", c.CI.CheckModel},
		{"ci.label_model", "", c.CI.LabelModel},
	}
	specs = appendWorkflowModelSpecs(specs, "review", c.ReviewAgent,
		c.ReviewModel, c.ReviewModelFast, c.ReviewModelLow, c.ReviewModelStandard, c.ReviewModelMedium,
		c.ReviewModelThorough, c.ReviewModelHigh, c.ReviewModelXHigh, c.ReviewModelMaximum, c.ReviewModelMax)
	specs = appendWorkflowModelSpecs(specs, "refine", c.RefineAgent,
		c.RefineModel, c.RefineModelFast, c.RefineModelLow, c.RefineModelStandard, c.RefineModelMedium,
		c.RefineModelThorough, c.RefineModelHigh, c.RefineModelXHigh, c.RefineModelMaximum, c.RefineModelMax)
	specs = appendWorkflowModelSpecs(specs, "fix", c.FixAgent,
		c.FixModel, c.FixModelFast, c.FixModelLow, c.FixModelStandard, c.FixModelMedium,
		c.FixModelThorough, c.FixModelHigh, c.FixModelXHigh, c.FixModelMaximum, c.FixModelMax)
	specs = appendWorkflowModelSpecs(specs, "security", c.SecurityAgent,
		c.SecurityModel, c.SecurityModelFast, c.SecurityModelLow, c.SecurityModelStandard, c.SecurityModelMedium,
		c.SecurityModelThorough, c.SecurityModelHigh, c.SecurityModelXHigh, c.SecurityModelMaximum, c.SecurityModelMax)
	specs = appendWorkflowModelSpecs(specs, "design", c.DesignAgent,
		c.DesignModel, c.DesignModelFast, c.DesignModelLow, c.DesignModelStandard, c.DesignModelMedium,
		c.DesignModelThorough, c.DesignModelHigh, c.DesignModelXHigh, c.DesignModelMaximum, c.DesignModelMax)
	for name, rt := range c.Review.Types {
		specs = append(specs, namedModelSpec{"review.types." + name + ".model", rt.Agent, rt.Model})
	}
	for name, at := range c.Analyze {
		specs = append(specs, namedModelSpec{"analyze." + name + ".model", at.Agent, at.Model})
	}
	for name, proj := range c.Projects {
		specs = append(specs,
			namedModelSpec{"projects." + name + ".review_model", "", proj.ReviewModel},
			namedModelSpec{"projects." + name + ".synthesis_model", "", proj.SynthesisModel},
		)
	}
	for name, acp := range c.ACP {
		specs = append(specs, namedModelSpec{"acp." + name + ".model", "", acp.Model})
	}
	return validateNamedModelSpecs(specs...)
}

func (c *RepoConfig) validateModelSpecs() error {
	specs := []namedModelSpec{
		{"model", c.Agent, c.Model},
		{"backup_model", c.BackupAgent, c.BackupModel},
		{"analyze_model", c.AnalyzeAgent, c.AnalyzeModel},
		{"classify_model", c.ClassifyAgent, c.ClassifyModel},
		{"classify_backup_model", c.ClassifyBackupAgent, c.ClassifyBackupModel},
		{"review_backup_model", c.ReviewBackupAgent, c.ReviewBackupModel},
		{"refine_backup_model", c.RefineBackupAgent, c.RefineBackupModel},
		{"fix_backup_model", c.FixBackupAgent, c.FixBackupModel},
		{"security_backup_model", c.SecurityBackupAgent, c.SecurityBackupModel},
		{"design_backup_model", c.DesignBackupAgent, c.DesignBackupModel},
	}
	specs = appendWorkflowModelSpecs(specs, "review", c.ReviewAgent,
		c.ReviewModel, c.ReviewModelFast, c.ReviewModelLow, c.ReviewModelStandard, c.ReviewModelMedium,
		c.ReviewModelThorough, c.ReviewModelHigh, c.ReviewModelXHigh, c.ReviewModelMaximum, c.ReviewModelMax)
	specs = appendWorkflowModelSpecs(specs, "refine", c.RefineAgent,
		c.RefineModel, c.RefineModelFast, c.RefineModelLow, c.RefineModelStandard, c.RefineModelMedium,
		c.RefineModelThorough, c.RefineModelHigh, c.RefineModelXHigh, c.RefineModelMaximum, c.RefineModelMax)
	specs = appendWorkflowModelSpecs(specs, "fix", c.FixAgent,
		c.FixModel, c.FixModelFast, c.FixModelLow, c.FixModelStandard, c.FixModelMedium,
		c.FixModelThorough, c.FixModelHigh, c.FixModelXHigh, c.FixModelMaximum, c.FixModelMax)
	specs = appendWorkflowModelSpecs(specs, "security", c.SecurityAgent,
		c.SecurityModel, c.SecurityModelFast, c.SecurityModelLow, c.SecurityModelStandard, c.SecurityModelMedium,
		c.SecurityModelThorough, c.SecurityModelHigh, c.SecurityModelXHigh, c.SecurityModelMaximum, c.SecurityModelMax)
	specs = appendWorkflowModelSpecs(specs, "design", c.DesignAgent,
		c.DesignModel, c.DesignModelFast, c.DesignModelLow, c.DesignModelStandard, c.DesignModelMedium,
		c.DesignModelThorough, c.DesignModelHigh, c.DesignModelXHigh, c.DesignModelMaximum, c.DesignModelMax)
	for name, rt := range c.Review.Types {
		specs = append(specs, namedModelSpec{"review.types." + name + ".model", rt.Agent, rt.Model})
	}
	for name, at := range c.Analyze {
		specs = append(specs, namedModelSpec{"analyze." + name + ".model", at.Agent, at.Model})
	}
	for name, acp := range c.ACP {
		specs = append(specs, namedModelSpec{"acp." + name + ".model", "", acp.Model})
	}
	return validateNamedModelSpecs(specs...)
}

func appendWorkflowModelSpecs(
	specs []namedModelSpec, workflow, agentName string,
	base, fast, low, standard, medium, thorough, high, xhigh, maximum, maxLevel string,
) []namedModelSpec {
	return append(specs,
		namedModelSpec{workflow + "_model", agentName, base},
		namedModelSpec{workflow + "_model_fast", agentName, fast},
		namedModelSpec{workflow + "_model_low", agentName, low},
		namedModelSpec{workflow + "_model_standard", agentName, standard},
		namedModelSpec{workflow + "_model_medium", agentName, medium},
		namedModelSpec{workflow + "_model_thorough", agentName, thorough},
		namedModelSpec{workflow + "_model_high", agentName, high},
		namedModelSpec{workflow + "_model_xhigh", agentName, xhigh},
		namedModelSpec{workflow + "_model_maximum", agentName, maximum},
		namedModelSpec{workflow + "_model_max", agentName, maxLevel},
	)
}
