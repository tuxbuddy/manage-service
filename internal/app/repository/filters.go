package repository

import (
	"encoding/json"
	"path"

	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

func filterParsedPackages(repo *model.Repository, pkgs []*parsedPackage) []*parsedPackage {
	include := parsePatterns(repo.IncludePackages)
	exclude := parsePatterns(repo.ExcludePackages)
	if len(include) == 0 && len(exclude) == 0 {
		return pkgs
	}
	out := make([]*parsedPackage, 0, len(pkgs))
	for _, pkg := range pkgs {
		if len(include) > 0 && !matchAny(include, pkg.pkg.Name) {
			continue
		}
		if matchAny(exclude, pkg.pkg.Name) {
			continue
		}
		out = append(out, pkg)
	}
	return out
}

func parsePatterns(raw string) []string {
	if raw == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func matchAny(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if ok, err := path.Match(pattern, name); err == nil && ok {
			return true
		}
		if pattern == name {
			return true
		}
	}
	return false
}
