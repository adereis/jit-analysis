package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "embed"
)

//go:embed template.html
var templateHTML string

// RawEvent represents a single JIT event row from the CSV.
type RawEvent struct {
	RequestID           string `json:"requestId"`
	RequestorID         string `json:"RequestorId"`
	Justification       string `json:"Justification"`
	ResourceDisplayType string `json:"ResourceDisplayType"`
	RequestedAccess     string `json:"RequestedAccess"`
	AutoApproved        string `json:"AutoApproved"`
	OperationName       string `json:"operationName"`
	EnvTime             string `json:"env_time"`
}

// Request is the aggregated model for a single JIT request.
type Request struct {
	ID            string
	Requestor     string
	Justification string
	ResourceTypes map[string]bool
	Roles         map[string]bool
	AutoApproved  bool
	SubmittedAt   time.Time
	ApprovedAt    time.Time
	GrantedAt     time.Time
	RevokedAt     time.Time
}

// ViewData is the top-level structure embedded in the HTML.
type ViewData struct {
	Users         []string      `json:"users"`
	ResourceTypes []string      `json:"resourceTypes"`
	Roles         []string      `json:"roles"`
	Requests      []ViewRequest `json:"requests"`
}

// ViewRequest is the minimal per-request data for the JS frontend.
type ViewRequest struct {
	ID                string  `json:"i"`
	UserIdx           int     `json:"u"`
	Justification     string  `json:"j"`
	ResourceTypeIdxs  []int   `json:"rt"`
	RoleIdxs          []int   `json:"ro"`
	AutoApproved      bool    `json:"aa"`
	SubmittedAt       int64   `json:"s"`
	ApprovedAt        int64   `json:"a"`
	GrantedAt         int64   `json:"g"`
	RevokedAt         int64   `json:"v"`
	TimeToApproveSec  float64 `json:"ta"`
	AccessDurationSec float64 `json:"ad"`
}

func main() {
	outputFlag := flag.String("o", "jit-dashboard.html", "output HTML file path")
	flag.Parse()

	if flag.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "Usage: %s [-o output.html] <csv-directory>\n", os.Args[0])
		os.Exit(1)
	}
	csvDir := flag.Arg(0)

	// Find all CSV files.
	csvFiles, err := filepath.Glob(filepath.Join(csvDir, "*.csv"))
	if err != nil {
		log.Fatalf("Error finding CSV files: %v", err)
	}
	if len(csvFiles) == 0 {
		log.Fatalf("No CSV files found in %s", csvDir)
	}
	sort.Strings(csvFiles)
	log.Printf("Found %d CSV files", len(csvFiles))

	// Parse all events.
	events, err := parseAllCSVFiles(csvFiles)
	if err != nil {
		log.Fatalf("Error parsing CSV files: %v", err)
	}
	log.Printf("Parsed %d events", len(events))

	// Aggregate events into requests.
	requests := aggregateRequests(events)
	log.Printf("Aggregated into %d requests", len(requests))

	// Build the view data with string interning.
	viewData := buildViewData(requests)
	log.Printf("View model: %d users, %d resource types, %d roles",
		len(viewData.Users), len(viewData.ResourceTypes), len(viewData.Roles))

	// Serialize view data to JSON.
	jsonBytes, err := json.Marshal(viewData)
	if err != nil {
		log.Fatalf("Error marshaling JSON: %v", err)
	}
	log.Printf("Embedded JSON size: %d bytes (%.1f KB)", len(jsonBytes), float64(len(jsonBytes))/1024)

	// Execute template and write output.
	tmpl, err := template.New("dashboard").Parse(templateHTML)
	if err != nil {
		log.Fatalf("Error parsing template: %v", err)
	}

	outFile, err := os.Create(*outputFlag)
	if err != nil {
		log.Fatalf("Error creating output file: %v", err)
	}
	defer outFile.Close()

	err = tmpl.Execute(outFile, struct {
		DataJSON template.JS
	}{
		DataJSON: template.JS(jsonBytes),
	})
	if err != nil {
		log.Fatalf("Error executing template: %v", err)
	}

	log.Printf("Dashboard written to %s", *outputFlag)
}

func parseAllCSVFiles(files []string) ([]RawEvent, error) {
	var all []RawEvent
	seen := make(map[string]bool) // dedup key: requestId|operationName|env_time

	for _, f := range files {
		events, err := parseCSVFile(f, seen)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", f, err)
		}
		all = append(all, events...)
		log.Printf("  %s: %d new events", filepath.Base(f), len(events))
	}
	return all, nil
}

func parseCSVFile(path string, seen map[string]bool) ([]RawEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := csv.NewReader(f)
	reader.LazyQuotes = true
	reader.FieldsPerRecord = -1 // variable fields

	// Read and skip header.
	_, err = reader.Read()
	if err != nil {
		return nil, fmt.Errorf("reading header: %w", err)
	}

	var events []RawEvent
	lineNum := 1
	for {
		lineNum++
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("  Warning: line %d in %s: %v (skipping)", lineNum, filepath.Base(path), err)
			continue
		}
		if len(record) == 0 || record[0] == "" {
			continue
		}

		// Strip BOM if present.
		payload := strings.TrimPrefix(record[0], "\xef\xbb\xbf")

		var event RawEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			log.Printf("  Warning: line %d in %s: JSON parse error: %v (skipping)", lineNum, filepath.Base(path), err)
			continue
		}

		// Dedup by (requestId, operationName, env_time).
		dedupKey := event.RequestID + "|" + event.OperationName + "|" + event.EnvTime
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		events = append(events, event)
	}
	return events, nil
}

func aggregateRequests(events []RawEvent) []Request {
	byID := make(map[string]*Request)

	for _, e := range events {
		r, ok := byID[e.RequestID]
		if !ok {
			r = &Request{
				ID:            e.RequestID,
				Requestor:     e.RequestorID,
				ResourceTypes: make(map[string]bool),
				Roles:         make(map[string]bool),
			}
			byID[e.RequestID] = r
		}

		// Collect resource types and roles from every event.
		if e.ResourceDisplayType != "" {
			r.ResourceTypes[e.ResourceDisplayType] = true
		}
		if e.RequestedAccess != "" {
			r.Roles[e.RequestedAccess] = true
		}

		// Take justification from any event that has one.
		if r.Justification == "" && e.Justification != "" {
			r.Justification = e.Justification
		}

		// Auto-approved flag.
		if strings.EqualFold(e.AutoApproved, "True") {
			r.AutoApproved = true
		}

		// Parse timestamp.
		t := parseTime(e.EnvTime)
		if t.IsZero() {
			continue
		}

		switch e.OperationName {
		case "Submitted":
			if r.SubmittedAt.IsZero() || t.Before(r.SubmittedAt) {
				r.SubmittedAt = t
			}
		case "Approve", "Approved":
			if r.ApprovedAt.IsZero() || t.Before(r.ApprovedAt) {
				r.ApprovedAt = t
			}
		case "Granted":
			if r.GrantedAt.IsZero() || t.Before(r.GrantedAt) {
				r.GrantedAt = t
			}
		case "Revoked", "Expired", "Canceled":
			// Take the latest revocation-type event.
			if r.RevokedAt.IsZero() || t.After(r.RevokedAt) {
				r.RevokedAt = t
			}
		}
	}

	// Convert map to sorted slice.
	requests := make([]Request, 0, len(byID))
	for _, r := range byID {
		requests = append(requests, *r)
	}
	sort.Slice(requests, func(i, j int) bool {
		return requests[i].SubmittedAt.Before(requests[j].SubmittedAt)
	})
	return requests
}

func buildViewData(requests []Request) ViewData {
	// Build intern tables.
	userSet := make(map[string]int)
	rtSet := make(map[string]int)
	roleSet := make(map[string]int)
	var users, resourceTypes, roles []string

	intern := func(set map[string]int, list *[]string, val string) int {
		if idx, ok := set[val]; ok {
			return idx
		}
		idx := len(*list)
		set[val] = idx
		*list = append(*list, val)
		return idx
	}

	var viewRequests []ViewRequest
	for _, r := range requests {
		userIdx := intern(userSet, &users, r.Requestor)

		var rtIdxs []int
		for rt := range r.ResourceTypes {
			rtIdxs = append(rtIdxs, intern(rtSet, &resourceTypes, rt))
		}
		sort.Ints(rtIdxs)

		var roleIdxs []int
		for role := range r.Roles {
			roleIdxs = append(roleIdxs, intern(roleSet, &roles, role))
		}
		sort.Ints(roleIdxs)

		vr := ViewRequest{
			ID:               r.ID,
			UserIdx:          userIdx,
			Justification:    r.Justification,
			ResourceTypeIdxs: rtIdxs,
			RoleIdxs:         roleIdxs,
			AutoApproved:     r.AutoApproved,
			SubmittedAt:      unixOrZero(r.SubmittedAt),
			ApprovedAt:       unixOrZero(r.ApprovedAt),
			GrantedAt:        unixOrZero(r.GrantedAt),
			RevokedAt:        unixOrZero(r.RevokedAt),
		}

		// Derived durations.
		if !r.SubmittedAt.IsZero() && !r.ApprovedAt.IsZero() {
			vr.TimeToApproveSec = math.Round(r.ApprovedAt.Sub(r.SubmittedAt).Seconds()*10) / 10
		}
		if !r.GrantedAt.IsZero() && !r.RevokedAt.IsZero() {
			vr.AccessDurationSec = math.Round(r.RevokedAt.Sub(r.GrantedAt).Seconds()*10) / 10
		}

		viewRequests = append(viewRequests, vr)
	}

	return ViewData{
		Users:         users,
		ResourceTypes: resourceTypes,
		Roles:         roles,
		Requests:      viewRequests,
	}
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	// Try RFC3339Nano first (handles sub-second precision + Z).
	t, err := time.Parse(time.RFC3339Nano, s)
	if err == nil {
		return t
	}
	// Try without timezone.
	t, err = time.Parse("2006-01-02T15:04:05", s)
	if err == nil {
		return t
	}
	return time.Time{}
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
