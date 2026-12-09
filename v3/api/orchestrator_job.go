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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
)

// Values of JobHistoryEntry.Result (Keyfactor.Orchestrators.Common.Enums.OrchestratorJobStatus.JobResult).
const (
	JobResultUnknown = 0
	JobResultSuccess = 2
	JobResultWarning = 3
	JobResultFailure = 4
)

// Values of JobHistoryEntry.Status (Keyfactor.Orchestrators.Common.Enums.OrchestratorJobStatus.JobStatus).
//
// A job that failed but will run again is CompletedWillRetry, not Completed: only Completed together with
// JobResultFailure is a final failure.
const (
	JobStatusInProcess          = 2
	JobStatusCompleted          = 3
	JobStatusCompletedWillRetry = 5
)

// ScheduledJob is one row of GET /OrchestratorJobs/ScheduledJobs: a job Command has queued for an
// orchestrator and that has not completed. Once a job completes it leaves this list and gets a history row.
type ScheduledJob struct {
	// Id is the job GUID, the value POST /CertificateStores/Certificates/Add|Remove returns.
	Id string `json:"Id"`
	// ClientMachine is the client machine of the target; may be empty.
	ClientMachine string `json:"ClientMachine"`
	// Target is "<ClientMachine> - <StorePath>" for a store job.
	Target string `json:"Target"`
	// JobType is, for example, "Management" or "Inventory".
	JobType string `json:"JobType"`
	// Requested is the request timestamp, as Command formats it.
	Requested string `json:"Requested"`
}

// JobHistoryEntry is one row of GET /OrchestratorJobs/JobHistory: a job run that has started or finished.
// There is no store filter on this endpoint, so a caller that needs one store's rows matches ClientMachine
// and StorePath itself. JobHistoryId increases within one store's rows but is not ordered across stores.
type JobHistoryEntry struct {
	JobHistoryId   int64  `json:"JobHistoryId"`
	JobId          string `json:"JobId"`
	JobType        string `json:"JobType"`
	AgentMachine   string `json:"AgentMachine"`
	ClientMachine  string `json:"ClientMachine"`
	StorePath      string `json:"StorePath"`
	OperationStart string `json:"OperationStart"`
	OperationEnd   string `json:"OperationEnd"`
	Message        string `json:"Message"`
	// Result is one of the JobResult* constants.
	Result int `json:"Result"`
	// Status is one of the JobStatus* constants.
	Status int `json:"Status"`
}

// jobStatusNames and jobResultNames map the enum names Command returns for Status and Result to the numeric
// constants above, keyed by the lower-cased name. A name that is not listed decodes to 0 (unknown / not final).
var (
	jobStatusNames = map[string]int{
		"inprocess":          JobStatusInProcess,
		"completed":          JobStatusCompleted,
		"completedwillretry": JobStatusCompletedWillRetry,
	}
	jobResultNames = map[string]int{
		"success": JobResultSuccess,
		"warning": JobResultWarning,
		"failure": JobResultFailure,
	}
)

// UnmarshalJSON decodes a JobHistory row. Command's v1 endpoint returns Status and Result as the enum NAMES
// ("Completed", "CompletedWillRetry", "Success", "Failure", ...), while its query language and the numeric
// constants above use numbers, so both forms are accepted. A name that is not known decodes to 0, which no
// caller treats as a final state, so a status Command adds later cannot break reading the history.
func (e *JobHistoryEntry) UnmarshalJSON(data []byte) error {
	type plain JobHistoryEntry // same fields, no methods: avoids recursing into this function
	aux := struct {
		*plain
		Result json.RawMessage `json:"Result"`
		Status json.RawMessage `json:"Status"`
	}{plain: (*plain)(e)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var err error
	if e.Result, err = decodeJobEnum(aux.Result, jobResultNames); err != nil {
		return err
	}
	if e.Status, err = decodeJobEnum(aux.Status, jobStatusNames); err != nil {
		return err
	}
	return nil
}

// decodeJobEnum reads a JSON number, a numeric string, or an enum name (see names) as an int.
func decodeJobEnum(raw json.RawMessage, names map[string]int) (int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	if raw[0] != '"' {
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			return 0, err
		}
		return n, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, err
	}
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		return n, nil
	}
	return names[strings.ToLower(s)], nil
}

// JobListArgs are the paging, filtering and sorting parameters shared by GetJobHistory and GetScheduledJobs.
// Zero values are not sent.
//
// Each call returns one page. With no ReturnLimit Command applies its own default page size, so a caller
// that needs every row must set ReturnLimit and walk PageReturned until a page comes back shorter than
// ReturnLimit.
type JobListArgs struct {
	// QueryString is a Command query-language filter, for example `JobType -eq "Inventory" AND Result -eq 2`.
	QueryString string
	// SortField is the field to sort by, for example "OperationEnd". When empty no sort is sent.
	SortField string
	// SortDescending selects descending order. Command's SortAscending parameter is an enum, not a flag:
	// 0 is ascending and 1 is descending, so true is sent as SortAscending=1. It is sent only when
	// SortField is set.
	SortDescending bool
	// ReturnLimit is the page size.
	ReturnLimit int
	// PageReturned is the 1-based page number.
	PageReturned int
}

func (a *JobListArgs) query() *apiQuery {
	q := &apiQuery{Query: []StringTuple{}}
	if a == nil {
		return q
	}
	if a.QueryString != "" {
		q.Query = append(q.Query, StringTuple{"QueryString", a.QueryString})
	}
	if a.SortField != "" {
		asc := "0"
		if a.SortDescending {
			asc = "1"
		}
		q.Query = append(q.Query, StringTuple{"SortField", a.SortField}, StringTuple{"SortAscending", asc})
	}
	if a.ReturnLimit > 0 {
		q.Query = append(q.Query, StringTuple{"ReturnLimit", strconv.Itoa(a.ReturnLimit)})
	}
	if a.PageReturned > 0 {
		q.Query = append(q.Query, StringTuple{"PageReturned", strconv.Itoa(a.PageReturned)})
	}
	return q
}

// GetScheduledJobs returns the jobs Command has queued for orchestrators that have not completed
// (GET /OrchestratorJobs/ScheduledJobs). A job that failed and will be retried is still listed here only
// while it is queued; see JobHistoryEntry for its attempts. It returns one page; see JobListArgs.
func (c *Client) GetScheduledJobs(args *JobListArgs) ([]ScheduledJob, error) {
	log.Println("[INFO] Getting scheduled orchestrator jobs")
	var out []ScheduledJob
	if err := c.getOrchestratorJobList("OrchestratorJobs/ScheduledJobs", args, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetJobHistory returns orchestrator job history rows (GET /OrchestratorJobs/JobHistory). It returns one
// page; see JobListArgs.
func (c *Client) GetJobHistory(args *JobListArgs) ([]JobHistoryEntry, error) {
	log.Println("[INFO] Getting orchestrator job history")
	var out []JobHistoryEntry
	if err := c.getOrchestratorJobList("OrchestratorJobs/JobHistory", args, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) getOrchestratorJobList(endpoint string, args *JobListArgs, out interface{}) error {
	headers := &apiHeaders{
		Headers: []StringTuple{
			{"x-keyfactor-api-version", "1"},
			{"x-keyfactor-requested-with", "APIClient"},
		},
	}
	resp, err := c.sendRequest(&request{
		Method:   "GET",
		Endpoint: endpoint,
		Headers:  headers,
		Query:    args.query(),
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// An empty body (a 204, or a 200 without content) is an empty list, not an error.
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("decoding the response of %s: %w", endpoint, err)
	}
	return nil
}
