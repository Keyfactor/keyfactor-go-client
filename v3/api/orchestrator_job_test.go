// Copyright 2024 Keyfactor
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newJobTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return &Client{
		AuthClient: &mockAuthConfig{
			serverConfig: newTestServerConfig(srv),
			httpClient:   testHTTPClientWithTimeout(srv, 5*time.Second),
		},
	}
}

func TestGetJobHistory_QueryAndDecode(t *testing.T) {
	var gotPath, gotRaw string
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRaw = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"JobHistoryId":42,"JobId":"j-1","JobType":"Management","ClientMachine":"cm","StorePath":"/p",` +
			`"OperationStart":"2026-01-01T00:00:00","OperationEnd":null,"Message":null,"Result":4,"Status":3}]`))
	})
	rows, err := c.GetJobHistory(&JobListArgs{
		QueryString: `JobId -eq "j-1"`, SortField: "OperationEnd", SortDescending: true, ReturnLimit: 10, PageReturned: 2,
	})
	if err != nil {
		t.Fatalf("GetJobHistory: %v", err)
	}
	if gotPath != "/KeyfactorAPI/OrchestratorJobs/JobHistory" {
		t.Errorf("path = %q", gotPath)
	}
	for _, want := range []string{"QueryString=JobId%20-eq%20%22j-1%22", "SortField=OperationEnd", "SortAscending=1", "ReturnLimit=10", "PageReturned=2"} {
		if !strings.Contains(gotRaw, want) {
			t.Errorf("query %q lacks %q", gotRaw, want)
		}
	}
	if len(rows) != 1 || rows[0].JobHistoryId != 42 || rows[0].Result != JobResultFailure || rows[0].Status != JobStatusCompleted ||
		rows[0].Message != "" || rows[0].StorePath != "/p" {
		t.Errorf("unexpected rows: %+v", rows)
	}
}

// Command's v1 JobHistory endpoint returns Status and Result as enum NAMES (verified against Command 25.5.1);
// numbers (and numeric strings) are accepted too, and a name this client does not know decodes to 0 instead of
// failing the whole read.
func TestGetJobHistory_DecodesEnumNamesAndNumbers(t *testing.T) {
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[` +
			`{"JobHistoryId":1,"JobId":"a","Status":"Completed","Result":"Success"},` +
			`{"JobHistoryId":2,"JobId":"b","Status":"CompletedWillRetry","Result":"Failure"},` +
			`{"JobHistoryId":3,"JobId":"c","Status":"InProcess","Result":"Unknown"},` +
			`{"JobHistoryId":4,"JobId":"d","Status":"Completed","Result":"Warning"},` +
			`{"JobHistoryId":5,"JobId":"e","Status":3,"Result":4},` +
			`{"JobHistoryId":6,"JobId":"f","Status":"5","Result":"2"},` +
			`{"JobHistoryId":7,"JobId":"g","Status":"SomethingNew","Result":null},` +
			`{"JobHistoryId":8,"JobId":"h"}` +
			`]`))
	})
	rows, err := c.GetJobHistory(nil)
	if err != nil {
		t.Fatalf("GetJobHistory: %v", err)
	}
	want := []struct{ status, result int }{
		{JobStatusCompleted, JobResultSuccess},
		{JobStatusCompletedWillRetry, JobResultFailure},
		{JobStatusInProcess, JobResultUnknown},
		{JobStatusCompleted, JobResultWarning},
		{JobStatusCompleted, JobResultFailure},
		{JobStatusCompletedWillRetry, JobResultSuccess},
		{0, 0},
		{0, 0},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i].Status != w.status || rows[i].Result != w.result {
			t.Errorf("row %d (%s): status=%d result=%d, want status=%d result=%d", i, rows[i].JobId, rows[i].Status, rows[i].Result, w.status, w.result)
		}
		if rows[i].JobHistoryId != int64(i+1) {
			t.Errorf("row %d: JobHistoryId = %d", i, rows[i].JobHistoryId)
		}
	}
}

func TestGetJobHistory_AscendingSortSendsZero(t *testing.T) {
	var gotRaw string
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotRaw = r.URL.RawQuery
		_, _ = w.Write([]byte(`[]`))
	})
	if _, err := c.GetJobHistory(&JobListArgs{SortField: "JobHistoryId"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotRaw, "SortAscending=0") {
		t.Errorf("query %q must send SortAscending=0 for ascending", gotRaw)
	}
	if _, err := c.GetJobHistory(nil); err != nil {
		t.Fatal(err)
	}
	if gotRaw != "" {
		t.Errorf("nil args must send no query, got %q", gotRaw)
	}
}

func TestGetScheduledJobs_Decode(t *testing.T) {
	var gotPath string
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`[{"Id":"g-1","ClientMachine":null,"Target":"cm - /p","JobType":"Management","Requested":"now"}]`))
	})
	jobs, err := c.GetScheduledJobs(&JobListArgs{ReturnLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/KeyfactorAPI/OrchestratorJobs/ScheduledJobs" {
		t.Errorf("path = %q", gotPath)
	}
	if len(jobs) != 1 || jobs[0].Id != "g-1" || jobs[0].Target != "cm - /p" {
		t.Errorf("unexpected jobs: %+v", jobs)
	}
}

// An empty body is an empty list, not an "EOF" error.
func TestGetJobLists_EmptyBodyIsEmptyList(t *testing.T) {
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	rows, err := c.GetJobHistory(nil)
	if err != nil || len(rows) != 0 {
		t.Errorf("GetJobHistory: rows=%v err=%v, want an empty list", rows, err)
	}
	jobs, err := c.GetScheduledJobs(nil)
	if err != nil || len(jobs) != 0 {
		t.Errorf("GetScheduledJobs: jobs=%v err=%v, want an empty list", jobs, err)
	}
}

// A body that is not the expected JSON fails with the endpoint named, not a bare decoder message, and a
// truncated body is an error, not an empty list.
func TestGetJobLists_MalformedBodyIsError(t *testing.T) {
	for name, body := range map[string]string{
		"not json":   `<html>oops</html>`,
		"truncated":  `[{"JobHistoryId":1,"JobId":"a"`,
		"not a list": `{"JobHistoryId":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			})
			rows, err := c.GetJobHistory(nil)
			if err == nil {
				t.Fatalf("want an error, got rows %+v", rows)
			}
			if !strings.Contains(err.Error(), "OrchestratorJobs/JobHistory") {
				t.Errorf("error %q does not name the endpoint", err.Error())
			}
			if rows != nil {
				t.Errorf("rows = %+v, want nil on error", rows)
			}
		})
	}
}

// A nil client returns an error instead of panicking.
func TestGetJobLists_NilClient(t *testing.T) {
	var c *Client
	if _, err := c.GetJobHistory(nil); err == nil {
		t.Error("GetJobHistory on a nil client: want an error")
	}
	if _, err := c.GetScheduledJobs(nil); err == nil {
		t.Error("GetScheduledJobs on a nil client: want an error")
	}
}

// The error status of a list call reaches the caller as an *HTTPError.
func TestGetJobLists_ErrorStatusIsHTTPError(t *testing.T) {
	c := newJobTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte("<html>504</html>"))
	})
	_, err := c.GetJobHistory(nil)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("error %T (%v) is not an *HTTPError with status 504", err, err)
	}
}
