package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

const (
	settingAuth     = "auth"
	settingBranding = "branding"
	settingDingTalk = "dingtalk"
	settingLDAP     = "ldap"
	settingMCP      = "mcp"
)

type authSettings struct {
	PublicRegistration bool `json:"public_registration"`
}

type brandingSettings struct {
	AppName        string `json:"app_name"`
	AppDescription string `json:"app_description"`
	AppIcon        string `json:"app_icon"`
}

func defaultBrandingSettings() brandingSettings {
	return brandingSettings{
		AppName:        "LinkSphere",
		AppDescription: "Let AI manage all your devices",
	}
}

func (a *App) loadAuthSettings(ctx context.Context) (authSettings, error) {
	setting, err := a.store.Repository().GetSystemSetting(ctx, settingAuth)
	if isNotFound(err) {
		return authSettings{}, nil
	}
	if err != nil {
		return authSettings{}, err
	}
	var out authSettings
	if err := json.Unmarshal([]byte(setting.ValueJSON), &out); err != nil {
		return authSettings{}, err
	}
	return out, nil
}

func (a *App) loadBrandingSettings(ctx context.Context) (brandingSettings, error) {
	a.brandingCacheMu.RLock()
	if a.brandingCacheValid {
		out := a.brandingCache
		a.brandingCacheMu.RUnlock()
		return out, nil
	}
	a.brandingCacheMu.RUnlock()

	out := defaultBrandingSettings()
	if a.store == nil {
		return out, nil
	}
	setting, err := a.store.Repository().GetSystemSetting(ctx, settingBranding)
	if isNotFound(err) {
		return out, nil
	}
	if err != nil {
		return brandingSettings{}, err
	}
	if err := json.Unmarshal([]byte(setting.ValueJSON), &out); err != nil {
		return brandingSettings{}, err
	}
	out = normalizeBrandingSettings(out)
	a.brandingCacheMu.Lock()
	a.brandingCache = out
	a.brandingCacheValid = true
	a.brandingCacheMu.Unlock()
	return out, nil
}

func normalizeBrandingSettings(value brandingSettings) brandingSettings {
	defaults := defaultBrandingSettings()
	value.AppName = strings.TrimSpace(value.AppName)
	value.AppDescription = strings.TrimSpace(value.AppDescription)
	value.AppIcon = strings.TrimSpace(value.AppIcon)
	if value.AppName == "" || value.AppName == "gosshd" || value.AppName == "GOSSHD" || value.AppName == "GOSSHD Bastion" {
		value.AppName = defaults.AppName
	}
	if value.AppDescription == "" || value.AppDescription == "AI service bastion" || value.AppDescription == "AI 服务堡垒机" {
		value.AppDescription = defaults.AppDescription
	}
	return value
}

func (a *App) clearBrandingCache() {
	a.brandingCacheMu.Lock()
	a.brandingCache = brandingSettings{}
	a.brandingCacheValid = false
	a.brandingCacheMu.Unlock()
}

type mcpSettings struct {
	BaseURL string `json:"base_url"`
}

func normalizeMCPSettings(value mcpSettings) (mcpSettings, error) {
	raw := strings.TrimSpace(value.BaseURL)
	if raw == "" {
		return mcpSettings{}, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return mcpSettings{}, errors.New("base_url must be a valid http:// or https:// URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return mcpSettings{}, errors.New("base_url must not include query parameters or fragments")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return mcpSettings{BaseURL: strings.TrimRight(parsed.String(), "/")}, nil
}

func (a *App) loadMCPSettings(ctx context.Context) (mcpSettings, error) {
	if a.store == nil {
		return mcpSettings{}, nil
	}
	setting, err := a.store.Repository().GetSystemSetting(ctx, settingMCP)
	if isNotFound(err) {
		return mcpSettings{}, nil
	}
	if err != nil {
		return mcpSettings{}, err
	}
	var out mcpSettings
	if err := json.Unmarshal([]byte(setting.ValueJSON), &out); err != nil {
		return mcpSettings{}, err
	}
	normalized, err := normalizeMCPSettings(out)
	if err != nil {
		return mcpSettings{}, nil
	}
	return normalized, nil
}

func (a *App) mcpPublicBaseURL(ctx context.Context, r *http.Request) string {
	if cfg, err := a.loadMCPSettings(ctx); err == nil && cfg.BaseURL != "" {
		return cfg.BaseURL
	}
	return publicBaseURL(r, a.cfg.publicHost())
}
