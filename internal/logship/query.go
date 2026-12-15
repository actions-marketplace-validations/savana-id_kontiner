package logship

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// History selects recent log entries for one workload.
type History struct {
	// One or more of Box, Workload, and Instance select the logs.
	Box      string
	Workload string
	Instance string
	Start    time.Time
	End      time.Time
	Limit    int
}

// QueryHistory retrieves a bounded page of recent logs, in chronological order.
func QueryHistory(ctx context.Context, client *http.Client, endpoint string, q History) ([]Entry, error) {
	if (q.Box == "" && q.Workload == "" && q.Instance == "") || !q.Start.Before(q.End) || q.Limit <= 0 || q.Limit > 1000 {
		return nil, errors.New("logship: history requires a box, workload, or instance, a valid range, and a limit of 1–1000")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("logship: Loki URL must be HTTP(S) without credentials, query, or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/loki/api/v1/query_range"
	// box and workload are stream labels; instance is structured metadata,
	// filtered after a selector that matches every workload stream.
	var sel []string
	if q.Box != "" {
		sel = append(sel, "box="+strconv.Quote(q.Box))
	}
	if q.Workload != "" {
		sel = append(sel, "workload="+strconv.Quote(q.Workload))
	}
	if len(sel) == 0 {
		sel = append(sel, `workload=~".+"`)
	}
	expr := "{" + strings.Join(sel, ", ") + "}"
	if q.Instance != "" {
		expr += " | instance=" + strconv.Quote(q.Instance)
	}
	params := url.Values{
		"query":     {expr},
		"start":     {strconv.FormatInt(q.Start.UnixNano(), 10)},
		"end":       {strconv.FormatInt(q.End.UnixNano(), 10)},
		"limit":     {strconv.Itoa(q.Limit)},
		"direction": {"backward"},
	}
	u.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query Loki: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Loki history unavailable: HTTP %d", resp.StatusCode)
	}

	const maxResponse = 32 << 20
	var result struct {
		Status string
		Data   struct {
			ResultType string
			Result     []struct {
				Values [][]json.RawMessage
			}
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read Loki history: %w", err)
	}
	if len(body) > maxResponse {
		return nil, errors.New("Loki history response is too large; use a smaller --limit")
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode Loki history: %w", err)
	}
	if result.Status != "success" || result.Data.ResultType != "streams" {
		return nil, errors.New("Loki did not return a successful log stream response")
	}
	var entries []Entry
	for _, stream := range result.Data.Result {
		for _, value := range stream.Values {
			if len(value) < 2 {
				return nil, errors.New("Loki returned an incomplete log entry")
			}
			var ts, line string
			if err := errors.Join(json.Unmarshal(value[0], &ts), json.Unmarshal(value[1], &line)); err != nil {
				return nil, fmt.Errorf("decode Loki log entry: %w", err)
			}
			ns, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("decode Loki log timestamp: %w", err)
			}
			entries = append(entries, Entry{TS: time.Unix(0, ns).UTC(), Line: line})
		}
	}
	if len(entries) > q.Limit {
		return nil, errors.New("Loki exceeded the requested log entry limit")
	}
	slices.Reverse(entries)
	slices.SortStableFunc(entries, func(a, b Entry) int { return a.TS.Compare(b.TS) })
	return entries, nil
}
