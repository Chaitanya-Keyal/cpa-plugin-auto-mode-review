package main

import "runtime/debug"

// This fork is not the upstream release. Source archives may lack VCS data.
func forkVersion(dev string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return dev
	}
	var revision, dirty string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value[:min(12, len(setting.Value))]
		case "vcs.modified":
			if setting.Value == "true" {
				dirty = ".dirty"
			}
		}
	}
	if revision == "" {
		return dev
	}
	return dev + "+g" + revision + dirty
}
