package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/itchyny/gojq"
	"github.com/nwidger/jsoncolor"
)

// Config holds the command line arguments
type Config struct {
	FolderPath string
	StartTime  time.Time
	EndTime    time.Time
	TimeField  string
	Query      *gojq.Query
	HasFilter  bool
	Timezone   *time.Location
	TailMode   bool
	Highlight  bool
}

func main() {
	// 1. Parse Command Line Arguments
	folderPtr := flag.String("folder", "", "Path to the folder containing JSON logs")
	startPtr := flag.String("start", "", "Start time (e.g., 2025-12-03T02:30:08.674713717Z)")
	endPtr := flag.String("end", "", "End time (e.g., 2025-12-03T03:30:08.674713717Z)")
	fieldPtr := flag.String("field", "timestamp", "The JSON field name for the time")
	queryPtr := flag.String("query", "", "Optional jq expression to filter logs (e.g., '.level == \"error\"')")
	timezonePtr := flag.String("timezone", "UTC", "Timezone for start and end times (e.g., 'America/New_York', 'Asia/Tokyo', 'UTC')")
	tailPtr := flag.Bool("tail", false, "Tail mode: monitor folder for new log entries (ignores start/end time)")
	highlightPtr := flag.Bool("highlight", true, "Enable syntax highlighting for JSON output")
	flag.Parse()

	if *folderPtr == "" {
		fmt.Println("Usage: logq --folder <path> [--start <iso_time> --end <iso_time>] [--tail] [--query <jq_expr>]")
		os.Exit(1)
	}

	// Tail mode doesn't require start/end times
	if !*tailPtr && (*startPtr == "" || *endPtr == "") {
		fmt.Println("Usage: logq --folder <path> --start <iso_time> --end <iso_time> [--query <jq_expr>]")
		fmt.Println("   or: logq --folder <path> --tail [--query <jq_expr>]")
		os.Exit(1)
	}

	// Parse timezone
	timezone, err := time.LoadLocation(*timezonePtr)
	if err != nil {
		log.Fatalf("Error parsing timezone '%s': %v", *timezonePtr, err)
	}

	// 2. Parse Times only for non-tail mode
	var startTime, endTime time.Time
	if !*tailPtr {
		startTime, err = parseInputTimeWithTimezone(*startPtr, timezone)
		if err != nil {
			log.Fatalf("Error parsing start time: %v", err)
		}
		endTime, err = parseInputTimeWithTimezone(*endPtr, timezone)
		if err != nil {
			log.Fatalf("Error parsing end time: %v", err)
		}
	}

	// 3. Compile the jq query if provided
	var compiledQuery *gojq.Query
	hasFilter := false
	if *queryPtr != "" {
		query, err := gojq.Parse(*queryPtr)
		if err != nil {
			log.Fatalf("Error parsing jq expression: %v", err)
		}
		compiledQuery = query
		hasFilter = true
	}

	config := Config{
		FolderPath: *folderPtr,
		StartTime:  startTime.UTC(),
		EndTime:    endTime.UTC(),
		TimeField:  *fieldPtr,
		Query:      compiledQuery,
		HasFilter:  hasFilter,
		Timezone:   timezone,
		TailMode:   *tailPtr,
		Highlight:  *highlightPtr,
	}

	if *tailPtr {
		fmt.Printf("Tailing logs in '%s'...\n", config.FolderPath)
		if hasFilter {
			fmt.Printf("Applying filter: %s\n", *queryPtr)
		}
		fmt.Println(strings.Repeat("-", 60))
		tailFolder(config)
	} else {
		timezoneDisplay := timezone.String()
		if timezone == time.UTC {
			timezoneDisplay = "UTC"
		}
		fmt.Printf("Searching in '%s' from %s to %s (input timezone: %s)...\n",
			config.FolderPath, config.StartTime, config.EndTime, timezoneDisplay)
		fmt.Println(strings.Repeat("-", 60))
		searchLogs(config)
	}

}

// searchLogs performs the original time-based log search
func searchLogs(config Config) {
	// Find files and process them concurrently
	var wg sync.WaitGroup

	// Optimize concurrency based on CPU cores (but cap to avoid too many open files)
	maxConcurrency := min(10, 20) // Conservative limit for file handles
	sem := make(chan struct{}, maxConcurrency)

	err := filepath.WalkDir(config.FolderPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".log") || strings.HasSuffix(d.Name(), ".json")) {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()

				// Acquire token
				sem <- struct{}{}
				defer func() { <-sem }() // Release token

				processFile(p, config)
			}(path)
		}
		return nil
	})

	if err != nil {
		log.Fatalf("Error walking directory: %v", err)
	}

	wg.Wait()
}

// tailFolder monitors all files in a folder for new log entries
func tailFolder(config Config) {
	// Track file positions for each file we're monitoring
	filePositions := make(map[string]int64)

	// Initial scan to get current file sizes
	err := filepath.WalkDir(config.FolderPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".log") || strings.HasSuffix(d.Name(), ".json")) {
			if info, err := os.Stat(path); err == nil {
				filePositions[path] = info.Size()
			}
		}
		return nil
	})

	if err != nil {
		log.Fatalf("Error scanning folder: %v", err)
	}

	fmt.Printf("Monitoring %d files...\\n", len(filePositions))

	// Monitor files every 100ms
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for range ticker.C {
		checkFilesForNewContent(config, filePositions)
	}
}

// checkFilesForNewContent checks all monitored files for new content
func checkFilesForNewContent(config Config, filePositions map[string]int64) {
	err := filepath.WalkDir(config.FolderPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".log") || strings.HasSuffix(d.Name(), ".json")) {
			checkFileForNewLines(path, config, filePositions)
		}
		return nil
	})

	if err != nil {
		log.Printf("Error checking files: %v", err)
	}
}

// checkFileForNewLines reads new lines from a file since last check
func checkFileForNewLines(filePath string, config Config, filePositions map[string]int64) {
	file, err := os.Open(filePath)
	if err != nil {
		return
	}
	defer file.Close()

	// Get current file size
	info, err := file.Stat()
	if err != nil {
		return
	}

	currentSize := info.Size()
	lastPosition, exists := filePositions[filePath]

	// If file is new, start from current end
	if !exists {
		filePositions[filePath] = currentSize
		return
	}

	// If file hasn't grown, nothing to read
	if currentSize <= lastPosition {
		return
	}

	// Seek to last known position
	if _, err := file.Seek(lastPosition, 0); err != nil {
		return
	}

	// Read new lines
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		// Process the line through our filter
		if config.HasFilter {
			// Parse JSON and apply jq filter
			var entry interface{}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}

			// Apply the jq query
			iter := config.Query.Run(entry)
			for {
				v, ok := iter.Next()
				if !ok {
					break
				}
				if _, ok := v.(error); ok {
					break
				}
				if isTruthy(v) {
					printLine(line, config.Highlight)
					break
				}
			}
		} else {
			// No filter, just print the line
			printLine(line, config.Highlight)
		}
	}

	// Update file position
	filePositions[filePath] = currentSize
}

// min returns the smaller of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// parseInputTime parses user input time with flexible formats
func parseInputTime(timeStr string) (time.Time, error) {
	// Input time formats in order of preference
	inputLayouts := []string{
		"2006-01-02T15:04:05Z07:00", // RFC3339 with timezone
		"2006-01-02T15:04:05Z",      // RFC3339 UTC
		"2006-01-02T15:04:05",       // Without timezone (assume UTC)
		"2006-01-02 15:04:05",       // Space separated
		time.RFC3339,                // Standard RFC3339
		time.RFC3339Nano,            // With nanoseconds
	}

	for _, layout := range inputLayouts {
		if t, err := time.Parse(layout, timeStr); err == nil {
			return t.UTC(), nil
		}
	}

	return time.Time{}, fmt.Errorf("unable to parse time '%s'. Supported formats: 2006-01-02T15:04:05Z, 2006-01-02T15:04:05, 2006-01-02 15:04:05", timeStr)
}

// parseInputTimeWithTimezone parses user input time with timezone support
func parseInputTimeWithTimezone(timeStr string, timezone *time.Location) (time.Time, error) {
	// Input time formats in order of preference
	inputLayouts := []string{
		"2006-01-02T15:04:05Z07:00", // RFC3339 with timezone (explicit timezone overrides input timezone)
		"2006-01-02T15:04:05Z",      // RFC3339 UTC (explicit UTC overrides input timezone)
		"2006-01-02T15:04:05",       // Without timezone (use provided timezone)
		"2006-01-02 15:04:05",       // Space separated (use provided timezone)
		time.RFC3339,                // Standard RFC3339
		time.RFC3339Nano,            // With nanoseconds
	}

	for i, layout := range inputLayouts {
		t, err := time.Parse(layout, timeStr)
		if err == nil {
			// If the time string has explicit timezone info (first two formats), use it as-is
			if i < 2 {
				return t, nil
			}
			// Otherwise, interpret the time in the specified timezone
			return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), timezone), nil
		}
	}

	return time.Time{}, fmt.Errorf("unable to parse time '%s'. Supported formats: 2006-01-02T15:04:05Z, 2006-01-02T15:04:05, 2006-01-02 15:04:05", timeStr)
}

func processFile(filePath string, config Config) {
	file, err := os.Open(filePath)
	if err != nil {
		log.Printf("Could not open file %s: %v", filePath, err)
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	// Use larger buffer for better I/O performance
	buf := make([]byte, 0, 128*1024)
	scanner.Buffer(buf, 2*1024*1024)

	// Pre-compile field search patterns for faster string matching
	fieldPattern := `"` + config.TimeField + `":`

	for scanner.Scan() {
		line := scanner.Text()

		// In tail mode, skip time filtering
		if !config.TailMode {
			// Fast string search - avoid JSON parsing entirely when possible
			fieldIndex := strings.Index(line, fieldPattern)
			if fieldIndex == -1 {
				continue
			}

			// Extract timestamp value directly from string without JSON parsing
			timeStr := extractTimestampFromJSON(line, fieldIndex+len(fieldPattern))
			if timeStr == "" {
				continue
			}

			// Parse the log timestamp with optimized parsing
			logTime, err := parseTimeOptimized(timeStr)
			if err != nil {
				continue
			}

			// Check time range first (fastest filter)
			if !isTimeInRange(logTime, config.StartTime, config.EndTime) {
				continue
			}
		}

		// Apply jq filter if provided (requires JSON parsing)
		if config.HasFilter {
			var entry interface{}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue // Skip invalid JSON
			}

			// Apply the jq query
			iter := config.Query.Run(entry)
			for {
				v, ok := iter.Next()
				if !ok {
					break
				}
				if _, ok := v.(error); ok {
					break // Skip on query error
				}
				// If the result is truthy, print the line
				if isTruthy(v) {
					printLine(line, config.Highlight)
					break
				}
			}
		} else {
			// No filter, just print the line
			printLine(line, config.Highlight)
		}
	}
} // isTruthy determines if a value is truthy in jq context
func isTruthy(v interface{}) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case string:
		return val != ""
	case float64:
		return val != 0
	case int:
		return val != 0
	case []interface{}:
		return len(val) > 0
	case map[string]interface{}:
		return len(val) > 0
	default:
		return true
	}
}

// extractTimestampFromJSON extracts timestamp value from JSON string without full parsing
func extractTimestampFromJSON(line string, startPos int) string {
	// Skip whitespace after colon
	for startPos < len(line) && (line[startPos] == ' ' || line[startPos] == '\t') {
		startPos++
	}

	if startPos >= len(line) || line[startPos] != '"' {
		return ""
	}

	// Find closing quote
	startPos++ // Skip opening quote
	quoteEnd := strings.Index(line[startPos:], `"`)
	if quoteEnd == -1 {
		return ""
	}

	return line[startPos : startPos+quoteEnd]
}

// parseTimeOptimized optimized for log file timestamp format: 2025-12-03T02:30:08.674713717Z
var timeLayouts = []string{
	time.RFC3339Nano,       // Primary format used in log files
	time.RFC3339,           // Fallback without nanoseconds
	"2006-01-02T15:04:05Z", // Simple UTC format
}

func parseTimeOptimized(timeStr string) (time.Time, error) {
	// Fast path: try RFC3339Nano first since it's the log file format
	if t, err := time.Parse(time.RFC3339Nano, timeStr); err == nil {
		return t.UTC(), nil
	}

	// Fallback to other formats if needed
	for _, layout := range timeLayouts[1:] {
		if t, err := time.Parse(layout, timeStr); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unable to parse time: %s", timeStr)
}

// isTimeInRange optimized time range checking
func isTimeInRange(logTime, startTime, endTime time.Time) bool {
	return !logTime.Before(startTime) && !logTime.After(endTime)
}

// printLine prints a line with optional JSON syntax highlighting using colorjson
func printLine(line string, highlight bool) {
	if !highlight {
		fmt.Println(line)
		return
	}

	// Check if output is going to a terminal
	fileInfo, _ := os.Stdout.Stat()
	if (fileInfo.Mode() & os.ModeCharDevice) == 0 {
		fmt.Println(line)
		return
	}

	// Try to format with colorjson
	var jsonData interface{}
	if err := json.Unmarshal([]byte(line), &jsonData); err == nil {
		// Valid JSON, use colorjson
		formatter := jsoncolor.NewFormatter()
		formatter.Indent = "" // No indentation for single-line logs

		// Format JSON with colors directly to stdout
		var buf strings.Builder
		if err := formatter.Format(&buf, []byte(line)); err == nil {
			// Remove extra newlines and spaces to keep single-line format
			output := strings.TrimSpace(buf.String())
			fmt.Println(output)
			return
		}
	}

	// Fallback to plain text
	fmt.Println(line)
}
