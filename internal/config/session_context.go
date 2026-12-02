package config

import "fmt"

type SessionContextConfig struct {
	Mode string `toml:"mode" comment:"Agent session context in commit and range review prompts: off | on (default off). Repos may only set off."`
}

func (c SessionContextConfig) Validate() error {
	if c.Mode != "" && c.Mode != "off" && c.Mode != "on" {
		return fmt.Errorf("session_context.mode must be off or on")
	}
	return nil
}

func SessionContextEnabled(repo *RepoConfig, global *Config) bool {
	return global != nil && global.SessionContext.Mode == "on" && (repo == nil || repo.SessionContext.Mode != "off")
}
