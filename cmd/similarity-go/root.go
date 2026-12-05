package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/paveg/similarity-go/internal/ast"
	"github.com/paveg/similarity-go/internal/config"
	"github.com/paveg/similarity-go/internal/similarity"
	"github.com/paveg/similarity-go/internal/worker"
)

const (
	// PercentageMultiplier is used to convert decimal to percentage.
	PercentageMultiplier = 100
	// ProgressReportingInterval defines how often progress is reported.
	ProgressReportingInterval = 100
)

var (
	version   = "dev"     // Will be set during build //nolint:gochecknoglobals // build-time variables
	gitCommit = "none"    //nolint:gochecknoglobals // build-time variables
	buildTime = "unknown" //nolint:gochecknoglobals // build-time variables
)

// CLIArgs represents the CLI-specific arguments that extend configuration.
type CLIArgs struct {
	configFile string
	output     string
	verbose    bool
}

func newRootCommand(args *CLIArgs) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "similarity-go [flags] <targets...>",
		Short: "Go code similarity detection tool",
		Long: `A CLI tool that uses AST analysis to find duplicate and similar code patterns in Go projects.

Targets can be:
  - Individual Go files: file1.go file2.go
  - Directories: ./internal ./cmd
  - Mixed: ./internal file.go ./pkg

Automatically scans directories recursively for .go files while ignoring:
  - Hidden files and directories (starting with .)
  - vendor/ directories
  - Build directories (bin/, build/, dist/, target/, .git/)

Detects similar code blocks that could be consolidated, helping with refactoring and maintaining code quality.`,
		Version: fmt.Sprintf("%s (commit: %s, built: %s)", version, gitCommit, buildTime),
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, targets []string) error {
			return runSimilarityCheck(args, cmd, targets)
		},
	}

	// Add flags - configuration will be loaded inside runSimilarityCheck
	rootCmd.Flags().StringVarP(&args.configFile, "config", "c", "", "config file path")
	rootCmd.Flags().StringVarP(&args.output, "output", "o", "", "output file (default: stdout)")
	rootCmd.Flags().BoolVarP(&args.verbose, "verbose", "v", false, "verbose output")

	// Allow overriding config values via flags - will be parsed in runSimilarityCheck
	rootCmd.Flags().Float64P("threshold", "t", 0, "similarity threshold (0.0-1.0)")
	rootCmd.Flags().StringP("format", "f", "", "output format (json|yaml)")
	rootCmd.Flags().IntP("workers", "w", 0, "number of parallel workers (0 = one per CPU, 1 = serial)")
	rootCmd.Flags().Bool("cache", false, "enable caching")
	rootCmd.Flags().String("ignore", "", "ignore file path")
	rootCmd.Flags().Int("min-lines", 0, "minimum function lines to analyze")

	return rootCmd
}

func applyFlagOverrides(cfg *config.Config, cmd *cobra.Command) error {
	// Apply flag overrides to configuration
	if threshold, _ := cmd.Flags().GetFloat64("threshold"); threshold > 0 {
		cfg.CLI.DefaultThreshold = threshold
	}
	if format, _ := cmd.Flags().GetString("format"); format != "" {
		cfg.CLI.DefaultFormat = format
	}
	if workers, _ := cmd.Flags().GetInt("workers"); workers > 0 {
		cfg.CLI.DefaultWorkers = workers
	}
	if cache, _ := cmd.Flags().GetBool("cache"); cmd.Flags().Changed("cache") {
		cfg.CLI.DefaultCache = cache
	}
	if ignore, _ := cmd.Flags().GetString("ignore"); ignore != "" {
		cfg.Ignore.DefaultFile = ignore
	}
	if minLines, _ := cmd.Flags().GetInt("min-lines"); minLines > 0 {
		cfg.CLI.DefaultMinLines = minLines
	}

	return cfg.Validate()
}

func runSimilarityCheck(args *CLIArgs, cmd *cobra.Command, targets []string) error {
	// Load and validate configuration
	cfg, err := loadAndConfigureSetup(args, cmd, targets)
	if err != nil {
		return err
	}

	// Initialize parser and detector
	parser := ast.NewParser()
	detector := similarity.NewDetectorWithConfig(cfg.CLI.DefaultThreshold, cfg)

	// Parse all target files
	allFunctions := parseAllTargets(parser, targets, cfg, args.verbose)
	analyzed, suppressed := withoutSuppressed(allFunctions)

	if args.verbose {
		_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Found %d functions for analysis (%d suppressed)\n",
			len(analyzed), suppressed)
	}

	// Find similar functions
	similarMatches, err := findSimilarFunctions(cfg, detector, analyzed, args.verbose)
	if err != nil {
		return err
	}

	// Generate and output results
	return generateAndOutputResults(allFunctions, suppressed, similarMatches, cfg, args.output)
}

// withoutSuppressed returns the functions to analyze, leaving out those marked with
// //similarity:ignore, and how many were left out.
func withoutSuppressed(functions []*ast.Function) ([]*ast.Function, int) {
	analyzed := make([]*ast.Function, 0, len(functions))
	for _, fn := range functions {
		if !fn.Suppressed {
			analyzed = append(analyzed, fn)
		}
	}

	return analyzed, len(functions) - len(analyzed)
}

// loadAndConfigureSetup loads configuration and logs setup information.
func loadAndConfigureSetup(args *CLIArgs, cmd *cobra.Command, targets []string) (*config.Config, error) {
	// Load configuration
	cfg, err := config.Load(args.configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Apply flag overrides
	if overrideErr := applyFlagOverrides(cfg, cmd); overrideErr != nil {
		return nil, fmt.Errorf("invalid configuration: %w", overrideErr)
	}

	if args.verbose {
		_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Running similarity analysis on targets: %v\n", targets)
		_, _ = fmt.Fprintf(
			os.Stderr,
			"[similarity-go] Configuration - Threshold: %.2f, Format: %s, Workers: %d, Cache: %v\n",
			cfg.CLI.DefaultThreshold,
			cfg.CLI.DefaultFormat,
			cfg.CLI.DefaultWorkers,
			cfg.CLI.DefaultCache,
		)
	}

	return cfg, nil
}

// findSimilarFunctions finds similar functions using appropriate processing method.
func findSimilarFunctions(
	cfg *config.Config,
	detector *similarity.Detector,
	allFunctions []*ast.Function,
	verbose bool,
) ([]similarity.Match, error) {
	if useParallel(cfg.CLI.DefaultWorkers) {
		return findSimilarFunctionsParallel(cfg, detector, allFunctions, verbose)
	}

	// Use serial processing
	if verbose {
		_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Using serial processing\n")
	}
	return detector.FindSimilarFunctions(allFunctions), nil
}

// useParallel reports whether to compare functions in parallel. One worker means serial;
// zero (the default) means one worker per CPU, as the worker pool reads it.
func useParallel(workers int) bool {
	return workers != 1
}

// findSimilarFunctionsParallel finds similar functions using parallel processing.
func findSimilarFunctionsParallel(
	cfg *config.Config,
	detector *similarity.Detector,
	allFunctions []*ast.Function,
	verbose bool,
) ([]similarity.Match, error) {
	if verbose {
		_, _ = fmt.Fprintf(
			os.Stderr,
			"[similarity-go] Using parallel processing with %d workers\n",
			cfg.CLI.DefaultWorkers,
		)
	}

	// Create progress callback for verbose mode
	var progressCallback func(completed, total int)
	if verbose {
		progressCallback = createProgressCallback()
	}

	// Use worker for parallel processing
	parallelWorker := worker.NewSimilarityWorker(detector, cfg.CLI.DefaultWorkers, cfg.CLI.DefaultThreshold)
	similarMatches, parallelErr := parallelWorker.FindSimilarFunctions(allFunctions, progressCallback)
	if parallelErr != nil {
		return nil, fmt.Errorf("parallel similarity calculation failed: %w", parallelErr)
	}

	return similarMatches, nil
}

// createProgressCallback creates a progress callback function for verbose output.
func createProgressCallback() func(completed, total int) {
	return func(completed, total int) {
		if completed%ProgressReportingInterval == 0 || completed == total {
			_, _ = fmt.Fprintf(os.Stderr, "\r[similarity-go] Progress: %d/%d comparisons (%.1f%%)",
				completed, total, float64(completed)/float64(total)*PercentageMultiplier)
			if completed == total {
				_, _ = fmt.Fprintf(os.Stderr, "\n")
			}
		}
	}
}

// generateAndOutputResults generates output data and writes it.
func generateAndOutputResults(
	allFunctions []*ast.Function,
	suppressedFunctions int,
	similarMatches []similarity.Match,
	cfg *config.Config,
	outputPath string,
) error {
	// Group similar matches for better output formatting
	similarGroups := groupSimilarMatches(similarMatches)

	// Prepare output
	output := map[string]any{
		"summary": map[string]any{
			"total_functions":      len(allFunctions),
			"suppressed_functions": suppressedFunctions,
			"similar_groups":       len(similarGroups),
			"total_duplications":   countDuplications(similarGroups),
		},
		"similar_groups": formatSimilarGroups(similarGroups, cfg),
	}

	// Output results
	return writeOutput(output, cfg.CLI.DefaultFormat, outputPath)
}

// writeOutput writes the given output in the specified format to the given output path.
func writeOutput(output map[string]any, format, outputPath string) error {
	outputWriter := os.Stdout
	if outputPath != "" {
		file, createErr := os.Create(outputPath)
		if createErr != nil {
			return fmt.Errorf("failed to create output file: %w", createErr)
		}
		defer file.Close()
		outputWriter = file
	}

	// Format output
	switch format {
	case "json":
		encoder := json.NewEncoder(outputWriter)
		encoder.SetIndent("", "  ")
		if encodeErr := encoder.Encode(output); encodeErr != nil {
			return fmt.Errorf("failed to encode JSON output: %w", encodeErr)
		}
	case "yaml":
		encoder := yaml.NewEncoder(outputWriter)
		defer encoder.Close()
		if yamlEncodeErr := encoder.Encode(output); yamlEncodeErr != nil {
			return fmt.Errorf("failed to encode YAML output: %w", yamlEncodeErr)
		}
	default:
		return fmt.Errorf("unsupported output format: %s", format)
	}

	return nil
}

// functionKey identifies a function by where it is. Function.Hash leaves out the file, so
// two functions with the same name, signature and lines in different files share a hash.
func functionKey(fn *ast.Function) string {
	return fmt.Sprintf("%s:%d:%s", fn.File, fn.StartLine, fn.Name)
}

// compareFunctions orders functions by file, then start line, then name.
func compareFunctions(a, b *ast.Function) int {
	return cmp.Or(
		cmp.Compare(a.File, b.File),
		cmp.Compare(a.StartLine, b.StartLine),
		cmp.Compare(a.Name, b.Name),
	)
}

// buildSimilarityGraph creates a graph of function similarities from matches.
func buildSimilarityGraph(
	matches []similarity.Match,
) (map[string]map[string]similarity.Match, map[string]*ast.Function) {
	functionGraph := make(map[string]map[string]similarity.Match)
	allFunctions := make(map[string]*ast.Function)

	for _, match := range matches {
		key1 := functionKey(match.Function1)
		key2 := functionKey(match.Function2)

		allFunctions[key1] = match.Function1
		allFunctions[key2] = match.Function2

		// Add edges in both directions
		if functionGraph[key1] == nil {
			functionGraph[key1] = make(map[string]similarity.Match)
		}
		if functionGraph[key2] == nil {
			functionGraph[key2] = make(map[string]similarity.Match)
		}

		functionGraph[key1][key2] = match
		functionGraph[key2][key1] = similarity.Match{
			Function1:  match.Function2,
			Function2:  match.Function1,
			Similarity: match.Similarity,
		}
	}

	return functionGraph, allFunctions
}

// groupSimilarMatches groups similar matches by functions that appear together.
// Uses transitive clustering to group functions that are similar to each other.
// The result does not depend on the order of matches: functions within a group are
// sorted by file and line, and groups by their first function.
func groupSimilarMatches(matches []similarity.Match) [][]similarity.Match {
	if len(matches) == 0 {
		return nil
	}

	functionGraph, allFunctions := buildSimilarityGraph(matches)
	groups := findConnectedGroups(functionGraph, allFunctions)

	return convertGroupsToMatches(groups, functionGraph)
}

// convertGroupsToMatches converts function groups to similarity match groups.
func convertGroupsToMatches(
	groups [][]*ast.Function,
	functionGraph map[string]map[string]similarity.Match,
) [][]similarity.Match {
	var result [][]similarity.Match

	for _, group := range groups {
		var groupMatches []similarity.Match

		// Every matched pair within the group, in a fixed order
		for i, func1 := range group {
			for _, func2 := range group[i+1:] {
				if match, exists := functionGraph[functionKey(func1)][functionKey(func2)]; exists {
					groupMatches = append(groupMatches, match)
				}
			}
		}

		result = append(result, groupMatches)
	}

	return result
}

// findConnectedGroups finds the connected components of the similarity graph that have
// more than one function, each sorted, and sorts the groups by their first function.
func findConnectedGroups(
	graph map[string]map[string]similarity.Match,
	allFunctions map[string]*ast.Function,
) [][]*ast.Function {
	visited := make(map[string]bool)
	var groups [][]*ast.Function

	for _, key := range slices.Sorted(maps.Keys(allFunctions)) {
		if visited[key] {
			continue
		}

		var group []*ast.Function
		dfsVisit(graph, allFunctions, key, visited, &group)
		if len(group) > 1 {
			slices.SortFunc(group, compareFunctions)
			groups = append(groups, group)
		}
	}

	slices.SortFunc(groups, func(a, b []*ast.Function) int {
		return compareFunctions(a[0], b[0])
	})

	return groups
}

// dfsVisit performs depth-first search to collect all connected functions.
func dfsVisit(graph map[string]map[string]similarity.Match, allFunctions map[string]*ast.Function,
	currentKey string, visited map[string]bool, group *[]*ast.Function) {
	visited[currentKey] = true
	*group = append(*group, allFunctions[currentKey])

	for neighborKey := range graph[currentKey] {
		if !visited[neighborKey] {
			dfsVisit(graph, allFunctions, neighborKey, visited, group)
		}
	}
}

// groupFunctions returns the distinct functions of a match group, sorted by file and line.
func groupFunctions(group []similarity.Match) []*ast.Function {
	seen := make(map[string]*ast.Function)
	for _, match := range group {
		seen[functionKey(match.Function1)] = match.Function1
		seen[functionKey(match.Function2)] = match.Function2
	}

	return slices.SortedFunc(maps.Values(seen), compareFunctions)
}

// countDuplications counts the total number of unique duplicate functions across all groups.
func countDuplications(groups [][]similarity.Match) int {
	uniqueFunctions := make(map[string]bool)

	for _, group := range groups {
		for _, fn := range groupFunctions(group) {
			uniqueFunctions[functionKey(fn)] = true
		}
	}

	return len(uniqueFunctions)
}

// formatSimilarGroups formats similarity groups for output. Each group lists all of its
// functions, and its score is the highest similarity between two of them.
func formatSimilarGroups(groups [][]similarity.Match, cfg *config.Config) []map[string]any {
	var result []map[string]any

	for _, group := range groups {
		if len(group) == 0 {
			continue
		}

		var functions []map[string]any
		for _, fn := range groupFunctions(group) {
			functions = append(functions, map[string]any{
				"file":       fn.File,
				"function":   fn.Name,
				"start_line": fn.StartLine,
				"end_line":   fn.EndLine,
				"hash":       fn.Hash(),
			})
		}

		score := 0.0
		for _, match := range group {
			score = max(score, match.Similarity)
		}

		result = append(result, map[string]any{
			"id":                  fmt.Sprintf("group_%d", len(result)+1),
			"similarity_score":    score,
			"functions":           functions,
			"refactor_suggestion": cfg.Output.RefactorSuggestion,
		})
	}

	return result
}

// parseGoFile parses a single Go file and returns functions that meet the minimum line criteria.
func parseGoFile(parser *ast.Parser, filePath string, cfg *config.Config, _ bool) ([]*ast.Function, error) {
	result := parser.ParseFile(filePath)
	if result.IsErr() {
		return nil, result.Error()
	}

	parseResult := result.Unwrap()
	var functions []*ast.Function

	// Filter functions by minimum lines
	for _, fn := range parseResult.Functions {
		if fn.LineCount >= cfg.CLI.DefaultMinLines {
			functions = append(functions, fn)
		}
	}

	return functions, nil
}

// parseAllTargets parses all target files and directories, returning all functions.
// Errors from individual targets are logged but do not stop processing.
func parseAllTargets(parser *ast.Parser, targets []string, cfg *config.Config, verbose bool) []*ast.Function {
	var allFunctions []*ast.Function

	for _, target := range targets {
		if verbose {
			_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Parsing target: %s\n", target)
		}

		// Process target (file or directory)
		var functions []*ast.Function
		var parseErr error

		if strings.HasSuffix(target, ".go") {
			functions, parseErr = parseGoFile(parser, target, cfg, verbose)
		} else {
			functions, parseErr = scanDirectory(parser, target, cfg, verbose)
		}

		if parseErr != nil {
			if verbose {
				_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Error processing %s: %v\n", target, parseErr)
			}
			continue
		}

		allFunctions = append(allFunctions, functions...)
	}

	return allFunctions
}

// scanDirectory recursively scans a directory for Go files and parses them.
func scanDirectory(parser *ast.Parser, dirPath string, cfg *config.Config, verbose bool) ([]*ast.Function, error) {
	info, err := os.Stat(dirPath)
	if err != nil {
		return nil, fmt.Errorf("cannot access %s: %w", dirPath, err)
	}

	if !info.IsDir() {
		return parseGoFile(parser, dirPath, cfg, verbose)
	}

	var allFunctions []*ast.Function
	walkFunc := createWalkFunc(parser, cfg, &allFunctions, verbose)

	err = filepath.Walk(dirPath, walkFunc)
	if err != nil {
		return nil, fmt.Errorf("error walking directory %s: %w", dirPath, err)
	}

	return allFunctions, nil
}

// createWalkFunc creates a filepath.WalkFunc for directory traversal.
func createWalkFunc(
	parser *ast.Parser,
	cfg *config.Config,
	allFunctions *[]*ast.Function,
	verbose bool,
) filepath.WalkFunc {
	return func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			if verbose {
				_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Error accessing %s: %v\n", path, err)
			}
			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		if shouldIgnoreFile(path, cfg) {
			if verbose {
				_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Ignoring %s\n", path)
			}
			return nil
		}

		return processGoFile(parser, path, cfg, allFunctions, verbose)
	}
}

// processGoFile parses a Go file and adds functions to the collection.
func processGoFile(
	parser *ast.Parser,
	path string,
	cfg *config.Config,
	allFunctions *[]*ast.Function,
	verbose bool,
) error {
	if verbose {
		_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Parsing file: %s\n", path)
	}

	functions, parseErr := parseGoFile(parser, path, cfg, verbose)
	if parseErr != nil {
		if verbose {
			_, _ = fmt.Fprintf(os.Stderr, "[similarity-go] Error parsing %s: %v\n", path, parseErr)
		}
		return nil
	}

	*allFunctions = append(*allFunctions, functions...)
	return nil
}

// shouldIgnoreFile determines if a file should be ignored based on configuration.
func shouldIgnoreFile(filePath string, cfg *config.Config) bool {
	// Skip hidden files and directories
	base := filepath.Base(filePath)
	if strings.HasPrefix(base, ".") {
		return true
	}

	// Skip vendor directories
	if strings.Contains(filePath, "/vendor/") || strings.Contains(filePath, "\\vendor\\") {
		return true
	}

	// Skip common build/output directories
	ignoreDirs := []string{"/bin/", "/build/", "/dist/", "/target/", "/.git/"}
	for _, ignoreDir := range ignoreDirs {
		if strings.Contains(filePath, ignoreDir) ||
			strings.Contains(filePath, strings.ReplaceAll(ignoreDir, "/", "\\")) {
			return true
		}
	}

	// Check .similarityignore file patterns
	if cfg.Ignore.DefaultFile != "" {
		return matchesIgnorePatterns(filePath, cfg.GetIgnoreFilePath())
	}

	return false
}

// matchesIgnorePatterns checks if a file path matches any patterns in the ignore file.
func matchesIgnorePatterns(filePath, ignoreFilePath string) bool {
	ignoreFile, err := os.Open(ignoreFilePath)
	if err != nil {
		// If ignore file doesn't exist or can't be read, don't ignore anything
		return false
	}
	defer ignoreFile.Close()

	scanner := bufio.NewScanner(ignoreFile)
	for scanner.Scan() {
		pattern := strings.TrimSpace(scanner.Text())

		// Skip empty lines and comments
		if pattern == "" || strings.HasPrefix(pattern, "#") {
			continue
		}

		// Check if pattern matches the file path
		if matchesPattern(filePath, pattern) {
			return true
		}
	}

	return false
}

// matchesPattern checks if a file path matches a glob-like pattern.
func matchesPattern(filePath, pattern string) bool {
	// Normalize path separators
	filePath = filepath.ToSlash(filePath)
	pattern = filepath.ToSlash(pattern)

	// Handle simple wildcards and exact matches
	matched, err := filepath.Match(pattern, filepath.Base(filePath))
	if err == nil && matched {
		return true
	}

	// Check if pattern matches anywhere in the path
	if strings.Contains(filePath, pattern) {
		return true
	}

	// Handle directory patterns (ending with /)
	if strings.HasSuffix(pattern, "/") {
		dirPattern := strings.TrimSuffix(pattern, "/")
		if strings.Contains(filePath, "/"+dirPattern+"/") || strings.HasPrefix(filePath, dirPattern+"/") {
			return true
		}
	}

	return false
}
