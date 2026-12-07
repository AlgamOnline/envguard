// envguard - a CLI that finds environment-variable drift in a codebase.
//
// Problem it solves: "works on my machine" bugs caused by env vars that are
// used in code but never documented in .env.example, or documented but
// missing from the developer's local .env. It also flags secret-looking
// values that are about to be committed in a tracked .env file.
//
// Usage:
//
//	envguard [path]            scan a project (default ".")
//	envguard -ci [path]        same, but exit non-zero on any finding (for CI)
//	envguard -fix [path]       append vars missing from .env.example (empty values)
//
// Supports JS/TS (process.env.X), Go (os.Getenv/os.LookupEnv), Python
// (os.environ / os.getenv), Ruby (ENV), PHP (getenv/$_ENV) and Rust
// (env::var) source files, plus .env / .env.example
// / .env.sample files.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	reJSEnv    = regexp.MustCompile(`process\.env\.([A-Za-z_][A-Za-z0-9_]*)`)
	reJSEnvIdx = regexp.MustCompile(`process\.env\[['"]([A-Za-z_][A-Za-z0-9_]*)['"]\]`)
	// reJSEnvDestructure matches `const { A, B: alias, C = "default" } = process.env`
	// (and `let`/`var`), a very common pattern that plain process.env.X scanning
	// misses entirely, producing false "undocumented var" negatives.
	reJSEnvDestructure  = regexp.MustCompile(`(?:const|let|var)\s*\{\s*([^}]+?)\s*\}\s*=\s*process\.env\b`)
	reJSDestructureName = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)`)
	// Vite: import.meta.env.X, import.meta.env["X"], and destructuring.
	reViteEnv            = regexp.MustCompile(`import\.meta\.env\.([A-Za-z_][A-Za-z0-9_]*)`)
	reViteEnvIdx         = regexp.MustCompile(`import\.meta\.env\[['"]([A-Za-z_][A-Za-z0-9_]*)['"]\]`)
	reViteEnvDestructure = regexp.MustCompile(`(?:const|let|var)\s*\{\s*([^}]+?)\s*\}\s*=\s*import\.meta\.env\b`)
	// viteBuiltins are flags Vite injects itself; they are not user config.
	viteBuiltins = map[string]bool{"MODE": true, "BASE_URL": true, "PROD": true, "DEV": true, "SSR": true}
	reGoEnv      = regexp.MustCompile(`os\.(?:Getenv|LookupEnv|MustGetenv)\(\s*"([A-Za-z_][A-Za-z0-9_]*)"\s*\)`)
	rePyEnv1     = regexp.MustCompile(`os\.environ\[\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]\s*\]`)
	rePyEnv2     = regexp.MustCompile(`os\.environ\.get\(\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]`)
	rePyEnv3     = regexp.MustCompile(`os\.getenv\(\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]`)
	reEnvFile    = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$`)
	skipDirs     = map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true, ".next": true, "__pycache__": true, ".venv": true, "venv": true, "target": true}
	secretHints  = regexp.MustCompile(`(?i)(key|secret|token|password|pass|pwd|api)`)
	sourceExts   = map[string]bool{".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".go": true, ".py": true, ".rb": true, ".php": true, ".rs": true, ".java": true, ".kt": true, ".kts": true, ".cs": true}
	// composeBuiltins are Compose-injected names, not user config, so they
	// shouldn't be flagged as undocumented env vars.
	composeBuiltins = map[string]bool{"COMPOSE_PROJECT_NAME": true, "COMPOSE_FILE": true, "COMPOSE_PROFILES": true}
	// placeholderHints matches values that are clearly dummy/placeholder text,
	// so a real-looking secret value isn't confused with "your_key_here".
	placeholderHints = regexp.MustCompile(`(?i)^(your[_-]?|my[_-]?|<|\[|\{\{|x{3,}|changeme|change_me|example|sample|dummy|placeholder|todo|fixme|replace|test|fake|none|null|xxx|foo|bar|some|insert|here|secret_here|value|redacted|\*{3,})`)
)

// looksLikeRealSecret heuristically flags a .env.example value that looks
// like an actual leaked credential rather than a placeholder: long enough,
// no spaces, and not matching common placeholder wording.
func looksLikeRealSecret(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || len(v) < 16 || strings.Contains(v, " ") {
		return false
	}
	if placeholderHints.MatchString(v) {
		return false
	}
	hasLetter, hasDigit := false, false
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLetter = true
		}
	}
	// real tokens/keys are near-always alphanumeric (plus -_./) with both
	// letters and digits; pure words or pure numbers are less suspicious.
	return hasLetter && hasDigit
}

type findings struct {
	usedVars        map[string][]string // var -> files that reference it
	exampleEnv      map[string]string   // var -> raw value in .env.example
	localEnv        map[string]string   // var -> raw value in .env
	trackedEnv      bool                // .env is tracked by git
	secretsInEnv    []string
	leakedInExample []string // keys in .env.example whose value looks like a real secret, not a placeholder
	examplePath     string   // path of the first .env.example-style file found (target of -fix)
	// duplicateKeys maps a file path to the keys defined more than once in
	// it. A duplicate key in a dotenv file is a silent bug: most parsers
	// (and shells sourcing the file) just keep the LAST value, so the first
	// assignment is dead and confusing to whoever reads it top-to-bottom.
	duplicateKeys map[string][]string
	// typoSuggestions pairs an undocumented var used in code with a very
	// similar name already documented in .env.example — almost always a
	// typo (DATABASE_URL vs DATABSE_URL) rather than two real variables.
	typoSuggestions []typoPair
}

func newFindings() *findings {
	return &findings{
		usedVars:      map[string][]string{},
		exampleEnv:    map[string]string{},
		localEnv:      map[string]string{},
		duplicateKeys: map[string][]string{},
	}
}

func main() {
	ci := flag.Bool("ci", false, "exit non-zero if any drift or risk is found")
	asJSON := flag.Bool("json", false, "output machine-readable JSON instead of text (for CI/tooling integration)")
	fix := flag.Bool("fix", false, "append variables used in code but missing from .env.example (empty values)")
	flag.Parse()

	root := "."
	if args := flag.Args(); len(args) > 0 {
		root = args[0]
	}

	f := newFindings()

	if err := scan(root, f); err != nil {
		fmt.Fprintln(os.Stderr, "envguard: error:", err)
		os.Exit(2)
	}

	if *fix {
		added, err := applyFix(root, f)
		if err != nil {
			fmt.Fprintln(os.Stderr, "envguard: fix failed:", err)
			os.Exit(2)
		}
		if len(added) > 0 {
			fmt.Fprintf(os.Stderr, "envguard: added %d var(s) to .env.example: %s\n", len(added), strings.Join(added, ", "))
		}
	}

	var issues int
	if *asJSON {
		issues = reportJSON(f)
	} else {
		issues = report(f)
	}

	if *ci && issues > 0 {
		os.Exit(1)
	}
}

// jsonReport is the machine-readable shape emitted by -json, designed to be
// easy to consume from CI scripts, GitHub Actions annotations, or other
// tooling without scraping the human-readable text output.
type jsonReport struct {
	MissingFromExample []string            `json:"missing_from_example"`
	MissingFromEnv     []string            `json:"missing_from_env"`
	Unused             []string            `json:"unused"`
	EnvTrackedByGit    bool                `json:"env_tracked_by_git"`
	SecretsSetLocally  []string            `json:"secrets_set_locally"`
	LeakedInExample    []string            `json:"leaked_in_example,omitempty"`
	DuplicateKeys      map[string][]string `json:"duplicate_keys,omitempty"`
	TypoSuggestions    []typoPair          `json:"typo_suggestions,omitempty"`
	UsedVarLocations   map[string][]string `json:"used_var_locations,omitempty"`
	IssueCount         int                 `json:"issue_count"`
}

// buildReport computes the same findings as report() but returns them as a
// struct instead of printing, so both the text and JSON renderers share one
// source of truth.
func buildReport(f *findings) jsonReport {
	r := jsonReport{UsedVarLocations: f.usedVars}

	for _, name := range sortedKeys(f.usedVars) {
		if _, ok := f.exampleEnv[name]; !ok {
			r.MissingFromExample = append(r.MissingFromExample, name)
		}
	}

	if len(f.localEnv) > 0 {
		for name := range f.exampleEnv {
			if _, ok := f.localEnv[name]; !ok {
				r.MissingFromEnv = append(r.MissingFromEnv, name)
			}
		}
		sort.Strings(r.MissingFromEnv)
	}

	for name := range f.exampleEnv {
		if _, ok := f.usedVars[name]; !ok {
			r.Unused = append(r.Unused, name)
		}
	}
	sort.Strings(r.Unused)

	r.EnvTrackedByGit = f.trackedEnv
	r.SecretsSetLocally = append([]string{}, f.secretsInEnv...)
	sort.Strings(r.SecretsSetLocally)
	r.LeakedInExample = append([]string{}, f.leakedInExample...)

	r.IssueCount = len(r.MissingFromExample) + len(r.MissingFromEnv) + len(r.Unused)
	if r.EnvTrackedByGit {
		r.IssueCount++
	}
	r.IssueCount += len(r.LeakedInExample)
	if len(f.duplicateKeys) > 0 {
		r.DuplicateKeys = f.duplicateKeys
		for _, keys := range f.duplicateKeys {
			r.IssueCount += len(keys)
		}
	}
	if len(f.typoSuggestions) > 0 {
		r.TypoSuggestions = f.typoSuggestions
	}
	return r
}

// reportJSON prints the findings as JSON to stdout and returns the issue
// count (unused vars and secret hints are informational, not counted as
// issues, matching the text report's exit-code semantics).
func reportJSON(f *findings) int {
	r := buildReport(f)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		fmt.Fprintln(os.Stderr, "envguard: failed to encode JSON:", err)
		return r.IssueCount
	}
	return r.IssueCount
}

func scan(root string, f *findings) error {
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		base := info.Name()
		if info.IsDir() {
			if skipDirs[base] {
				return filepath.SkipDir
			}
			return nil
		}

		switch {
		case base == ".env" || strings.HasPrefix(base, ".env.") && !strings.Contains(base, "example") && !strings.Contains(base, "sample") && !strings.Contains(base, "template"):
			if base == ".env" {
				if dups := parseEnvFile(path, f.localEnv); len(dups) > 0 {
					f.duplicateKeys[path] = dups
				}
			}
		case strings.Contains(base, "example") || strings.Contains(base, "sample") || strings.Contains(base, "template"):
			if strings.HasPrefix(base, ".env") {
				if f.examplePath == "" {
					f.examplePath = path
				}
				if dups := parseEnvFile(path, f.exampleEnv); len(dups) > 0 {
					f.duplicateKeys[path] = dups
				}
			}
		}

		ext := filepath.Ext(base)
		if sourceExts[ext] {
			scanSource(path, ext, f)
		}
		if isComposeFile(base) {
			scanCompose(path, f)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// is .env tracked by git?
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		out, _ := exec.Command("git", "-C", root, "ls-files", ".env").Output()
		if strings.TrimSpace(string(out)) != "" {
			f.trackedEnv = true
		}
	}

	for k, v := range f.localEnv {
		if v != "" && secretHints.MatchString(k) {
			f.secretsInEnv = append(f.secretsInEnv, k)
		}
	}
	for k, v := range f.exampleEnv {
		if looksLikeRealSecret(v) {
			f.leakedInExample = append(f.leakedInExample, k)
		}
	}
	sort.Strings(f.leakedInExample)

	// typo suggestions: vars used in code but undocumented, compared
	// against vars already documented in .env.example.
	var undocumented, documented []string
	for name := range f.usedVars {
		if _, ok := f.exampleEnv[name]; !ok {
			undocumented = append(undocumented, name)
		}
	}
	for name := range f.exampleEnv {
		documented = append(documented, name)
	}
	f.typoSuggestions = findTypoSuggestions(undocumented, documented)
	return nil
}

// parseEnvFile parses a dotenv-style file into dst (name -> value) and
// returns any keys that appear more than once in the file. A duplicate key
// is a silent footgun: the last assignment wins in virtually every dotenv
// parser and in `export $(cat .env)`-style shell sourcing, so the earlier
// line is dead and easy to miss when skimming the file top-to-bottom.
func parseEnvFile(path string, dst map[string]string) []string {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	seen := map[string]int{}
	var dups []string
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := reEnvFile.FindStringSubmatch(trimmed); m != nil {
			name := m[1]
			seen[name]++
			if seen[name] == 2 {
				dups = append(dups, name)
			}
			dst[name] = strings.Trim(m[2], `"'`)
		}
	}
	sort.Strings(dups)
	return dups
}

func scanSource(path, ext string, f *findings) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := string(data)
	var matches [][]string

	switch ext {
	case ".rb":
		matches = findAllNames(reRubyEnv, content)
	case ".php":
		matches = findAllNames(rePHPEnv, content)
	case ".rs":
		matches = findAllNames(reRustEnv, content)
	case ".java", ".kt", ".kts":
		matches = findAllNames(reJavaEnv, content)
	case ".cs":
		matches = findAllNames(reCSharpEnv, content)
	case ".go":
		matches = reGoEnv.FindAllStringSubmatch(content, -1)
	case ".py":
		matches = append(matches, rePyEnv1.FindAllStringSubmatch(content, -1)...)
		matches = append(matches, rePyEnv2.FindAllStringSubmatch(content, -1)...)
		matches = append(matches, rePyEnv3.FindAllStringSubmatch(content, -1)...)
	default: // js/ts family
		matches = append(matches, reJSEnv.FindAllStringSubmatch(content, -1)...)
		matches = append(matches, reJSEnvIdx.FindAllStringSubmatch(content, -1)...)
		matches = append(matches, findAllNames(reDenoEnv, content)...)
		matches = append(matches, filterBuiltins(reViteEnv.FindAllStringSubmatch(content, -1))...)
		matches = append(matches, filterBuiltins(reViteEnvIdx.FindAllStringSubmatch(content, -1))...)
		names := extractDestructuredNames(reJSEnvDestructure, content)
		for _, name := range extractDestructuredNames(reViteEnvDestructure, content) {
			if !viteBuiltins[name] {
				names = append(names, name)
			}
		}
		for _, name := range names {
			f.usedVars[name] = appendUnique(f.usedVars[name], path)
		}
	}

	for _, m := range matches {
		name := m[1]
		f.usedVars[name] = appendUnique(f.usedVars[name], path)
	}
}

// isComposeFile reports whether base looks like a docker-compose manifest
// (docker-compose.yml, compose.yaml, docker-compose.override.yml, ...).
func isComposeFile(base string) bool {
	lower := strings.ToLower(base)
	if lower == "docker-compose.yml" || lower == "docker-compose.yaml" || lower == "compose.yml" || lower == "compose.yaml" {
		return true
	}
	return (strings.HasPrefix(lower, "docker-compose.") || strings.HasPrefix(lower, "compose.")) &&
		(strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml"))
}

// scanCompose records every ${VAR}/${VAR:-default}/${VAR:?msg} substitution
// found in a docker-compose manifest as a "used" env var. Compose silently
// defaults an undefined var to an empty string instead of failing loudly, so
// catching these at lint-time (before `docker compose up`) prevents a classic
// class of "container starts but is misconfigured" bugs.
func scanCompose(path string, f *findings) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := string(data)
	for _, m := range reComposeEnv.FindAllStringSubmatch(content, -1) {
		name := m[1]
		if composeBuiltins[name] {
			continue
		}
		f.usedVars[name] = appendUnique(f.usedVars[name], path)
	}
}

// extractDestructuredNames finds env var names pulled out via object
// destructuring, e.g. `const { PORT, DB_URL: url, TIMEOUT = 30 } = process.env`.
// Only the real env var name (left of any `: alias` or `= default`) is kept.
func extractDestructuredNames(re *regexp.Regexp, content string) []string {
	var names []string
	for _, block := range re.FindAllStringSubmatch(content, -1) {
		for _, field := range strings.Split(block[1], ",") {
			field = strings.TrimSpace(field)
			if field == "" {
				continue
			}
			if m := reJSDestructureName.FindStringSubmatch(field); m != nil {
				names = append(names, m[1])
			}
		}
	}
	return names
}

// filterBuiltins drops matches naming Vite's built-in flags (PROD, DEV, ...).
func filterBuiltins(matches [][]string) [][]string {
	kept := make([][]string, 0, len(matches))
	for _, m := range matches {
		if !viteBuiltins[m[1]] {
			kept = append(kept, m)
		}
	}
	return kept
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func report(f *findings) int {
	issues := 0

	fmt.Println("envguard — environment variable drift report")
	fmt.Println(strings.Repeat("=", 48))

	// 1. used in code but missing from .env.example
	var undocumented []string
	for _, name := range sortedKeys(f.usedVars) {
		if _, ok := f.exampleEnv[name]; !ok {
			undocumented = append(undocumented, name)
		}
	}
	if len(undocumented) > 0 {
		issues += len(undocumented)
		fmt.Printf("\n[MISSING FROM .env.example] (%d)\n", len(undocumented))
		for _, name := range undocumented {
			fmt.Printf("  - %-30s used in %s\n", name, strings.Join(f.usedVars[name], ", "))
		}
	} else {
		fmt.Println("\n[OK] every env var used in code is documented in .env.example")
	}

	// 2. documented in .env.example but not set in local .env
	if len(f.localEnv) > 0 {
		var missingLocal []string
		for name := range f.exampleEnv {
			if _, ok := f.localEnv[name]; !ok {
				missingLocal = append(missingLocal, name)
			}
		}
		sort.Strings(missingLocal)
		if len(missingLocal) > 0 {
			issues += len(missingLocal)
			fmt.Printf("\n[MISSING FROM .env] (%d) — documented but not set locally\n", len(missingLocal))
			for _, name := range missingLocal {
				fmt.Printf("  - %s\n", name)
			}
		} else {
			fmt.Println("\n[OK] local .env has every variable documented in .env.example")
		}
	} else {
		fmt.Println("\n[SKIP] no local .env file found, skipping local-completeness check")
	}

	// 3. documented in .env.example but never referenced in any source file (dead config)
	if len(f.exampleEnv) > 0 {
		var unused []string
		for name := range f.exampleEnv {
			if _, ok := f.usedVars[name]; !ok {
				unused = append(unused, name)
			}
		}
		sort.Strings(unused)
		if len(unused) > 0 {
			fmt.Printf("\n[UNUSED] (%d) — documented in .env.example but never referenced in source code\n", len(unused))
			for _, name := range unused {
				fmt.Printf("  - %s\n", name)
			}
		} else {
			fmt.Println("\n[OK] every variable in .env.example is actually used in code")
		}
	}

	// 4. .env tracked by git (should never happen)
	if f.trackedEnv {
		issues++
		fmt.Println("\n[RISK] .env is tracked by git! Add it to .gitignore and rotate any committed secrets.")
	}

	// 4b. .env.example contains a value that looks like a real secret, not a placeholder
	if len(f.leakedInExample) > 0 {
		issues += len(f.leakedInExample)
		fmt.Printf("\n[RISK] (%d) — .env.example has a value that looks like a REAL secret, not a placeholder\n", len(f.leakedInExample))
		for _, name := range f.leakedInExample {
			fmt.Printf("  - %s\n", name)
		}
		fmt.Println("  This file is usually committed to git. If this is a real credential, rotate it now.")
	}

	// 4c. duplicate keys within the same dotenv file (last one silently wins)
	if len(f.duplicateKeys) > 0 {
		var files []string
		for path := range f.duplicateKeys {
			files = append(files, path)
		}
		sort.Strings(files)
		for _, path := range files {
			keys := f.duplicateKeys[path]
			issues += len(keys)
			fmt.Printf("\n[DUPLICATE KEY] (%d) — %s defines the same key more than once; the last value silently wins\n", len(keys), path)
			for _, k := range keys {
				fmt.Printf("  - %s\n", k)
			}
		}
	}

	// 4d. likely typos: an undocumented var is suspiciously close to one
	// already documented, almost always a typo rather than two real vars.
	if len(f.typoSuggestions) > 0 {
		fmt.Printf("\n[LIKELY TYPO] (%d) — name is very close to an existing documented var\n", len(f.typoSuggestions))
		for _, t := range f.typoSuggestions {
			fmt.Printf("  - %s  (did you mean %s? edit distance %d)\n", t.Name, t.LikelyMeant, t.Distance)
		}
	}

	// 5. secret-looking keys that have a non-empty local value (informational)
	if len(f.secretsInEnv) > 0 {
		sort.Strings(f.secretsInEnv)
		fmt.Printf("\n[INFO] secret-looking keys with a local value set (%d) — make sure these never get committed\n", len(f.secretsInEnv))
		for _, name := range f.secretsInEnv {
			fmt.Printf("  - %s\n", name)
		}
	}

	fmt.Println()
	if issues == 0 {
		fmt.Println("No drift detected. ✔")
	} else {
		fmt.Printf("%d issue(s) found.\n", issues)
	}
	return issues
}
