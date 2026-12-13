package build

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"bonanza.build/pkg/label"
)

// noneRepoPlatformName is the name of the built-in repo platform that
// has no workers and no properties.
const noneRepoPlatformName = "none"

var bareRuleNameRegexp = regexp.MustCompile(`^[a-zA-Z_]\w*$`)

// repoStrategy holds the repo platforms on which module extensions and
// repository rules are evaluated, as provided through --repo_strategy.
type repoStrategy struct {
	defaultRepoPlatformName string
	entries                 []repoStrategyEntry
}

type repoStrategyEntry struct {
	// Either the name or the canonical Starlark identifier of a
	// module extension or repository rule.
	rule             string
	repoPlatformName string
}

// getRepoStrategy converts the values of --repo_strategy, of shape
// [<rule>=]<platform>, to a list of entries that is sorted by rule.
//
// Values are interpreted the way Bazel interprets the ones of
// --strategy: they are split at the first "=", and if a rule is
// provided multiple times, the last value wins. Rules that the build
// doesn't use are accepted, while repo platforms that don't exist are
// not.
//
// Unlike --strategy, a value without a rule sets the default, for
// which Bazel has --spawn_strategy, and a single repo platform is
// provided instead of a list.
func getRepoStrategy(flags []string, repoPlatforms []repoPlatform) (repoStrategy, error) {
	repoPlatformNames := make([]string, 0, len(repoPlatforms)+1)
	for _, repoPlatform := range repoPlatforms {
		repoPlatformNames = append(repoPlatformNames, repoPlatform.name)
	}
	repoPlatformNames = append(repoPlatformNames, noneRepoPlatformName)
	slices.Sort(repoPlatformNames)

	strategy := repoStrategy{defaultRepoPlatformName: defaultRepoPlatformName}
	repoPlatformNamesByRule := map[string]string{}
	for _, flag := range flags {
		// Bazel treats values starting with "=" as ones that
		// don't have a key.
		separator := max(strings.IndexByte(flag, '='), 0)
		rule, repoPlatformName := flag[:separator], strings.TrimPrefix(flag[separator:], "=")
		if !slices.Contains(repoPlatformNames, repoPlatformName) {
			return repoStrategy{}, fmt.Errorf("--repo_strategy=%s: %#v is not a repo platform, valid values are: %s", flag, repoPlatformName, strings.Join(repoPlatformNames, ", "))
		}
		if rule == "" {
			strategy.defaultRepoPlatformName = repoPlatformName
			continue
		}
		if !bareRuleNameRegexp.MatchString(rule) {
			// Normalize identifiers, so that they match
			// the ones of module extensions and repository
			// rules that are evaluated by the build.
			identifier, err := label.NewCanonicalStarlarkIdentifier(rule)
			if err != nil {
				return repoStrategy{}, fmt.Errorf("--repo_strategy=%s: %#v is neither the name nor the canonical Starlark identifier of a module extension or repository rule", flag, rule)
			}
			rule = identifier.String()
		}
		repoPlatformNamesByRule[rule] = repoPlatformName
	}

	for rule, repoPlatformName := range repoPlatformNamesByRule {
		strategy.entries = append(strategy.entries, repoStrategyEntry{
			rule:             rule,
			repoPlatformName: repoPlatformName,
		})
	}
	slices.SortFunc(strategy.entries, func(a, b repoStrategyEntry) int {
		return strings.Compare(a.rule, b.rule)
	})
	return strategy, nil
}
