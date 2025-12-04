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
}

func main() {
	// 1. Parse Command Line Arguments
	folderPtr := flag.String("folder", "", "Path to the folder containing JSON logs")
	startPtr := flag.String("start", "", "Start time (e.g., 2025-12-03T02:30:08.674713717Z)")
	endPtr := flag.String("end", "", "End time (e.g., 2025-12-03T03:30:08.674713717Z)")
	fieldPtr := flag.String("field", "timestamp", "The JSON field name for the time")
	queryPtr := flag.String("query", "", "Optional jq expression to filter logs (e.g., '.level == \"error\"')")
	timezonePtr := flag.String("timezone", "UTC", "Timezone for start and end times (e.g., 'America/New_York', 'Asia/Tokyo', 'UTC')")
	flag.Parse()

	if *folderPtr == "" || *startPtr == "" || *endPtr == "" {
		fmt.Println("Usage: logq --folder <path> --start <iso_time> --end <iso_time>")
		os.Exit(1)
	}

	// Parse timezone
	timezone, err := time.LoadLocation(*timezonePtr)
	if err != nil {
		log.Fatalf("Error parsing timezone '%s': %v", *timezonePtr, err)
	}

	// 2. Parse Times - support multiple formats and convert from specified timezone to UTC
	startTime, err := parseInputTimeWithTimezone(*startPtr, timezone)
	if err != nil {
		log.Fatalf("Error parsing start time: %v", err)
	}
	endTime, err := parseInputTimeWithTimezone(*endPtr, timezone)
	if err != nil {
		log.Fatalf("Error parsing end time: %v", err)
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
	}

	timezoneDisplay := timezone.String()
	if timezone == time.UTC {
		timezoneDisplay = "UTC"
	}
	fmt.Printf("Searching in '%s' from %s to %s (input timezone: %s)...\n",
		config.FolderPath, config.StartTime, config.EndTime, timezoneDisplay)
	fmt.Println(strings.Repeat("-", 60))

	// 4. Find files and process them concurrently
	var wg sync.WaitGroup

	// Optimize concurrency based on CPU cores (but cap to avoid too many open files)
	maxConcurrency := min(10, 20) // Conservative limit for file handles
	sem := make(chan struct{}, maxConcurrency)

	err = filepath.WalkDir(config.FolderPath, func(path string, d fs.DirEntry, err error) error {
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
					fmt.Println(line)
					break
				}
			}
		} else {
			// No filter, just print the line
			fmt.Println(line)
		}
	}
}

// isTruthy determines if a value is truthy in jq context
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
