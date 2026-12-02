package config

import "regexp"

const DefaultPluginRepo = "zhoujiannan-nb/mini_code-plugins"

var pluginIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func ValidPluginID(s string) bool { return pluginIDPattern.MatchString(s) }

var pluginRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,38}/[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)

func ValidPluginRepo(s string) bool { return pluginRepoPattern.MatchString(s) }
