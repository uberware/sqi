// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

// Tests for submit.go.
//
// Submitter.Submit exercises the full parse→validate→expand→persist pipeline.
// All tests use fake.New() as the store so no real database is required.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// seedSubmitPrereqs inserts a farm and queue into st and returns their IDs.
func seedSubmitPrereqs(t *testing.T, st *fake.Store) (farmID, queueID string) {
	t.Helper()
	ctx := t.Context()

	farm, err := st.CreateFarm(ctx, store.Farm{
		ID:   uuid.NewString(),
		Name: "test-farm-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err := st.CreateQueue(ctx, store.Queue{
		ID:     uuid.NewString(),
		FarmID: farm.ID,
		Name:   "test-queue-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	return farm.ID, queue.ID
}

// minimalJSON returns a minimal valid OpenJD template as a JSON string.
// The name must be unique across submissions in the same test.
func minimalJSON(name string) string {
	return `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "` + name + `",
  "steps": [
    {
      "name": "Step1",
      "script": {
        "actions": {
          "onRun": { "command": "echo", "args": ["hello"] }
        }
      }
    }
  ]
}`
}

// ── Successful submission — minimal template ───────────────────────────────────

func TestSubmitter_Submit_Minimal(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), minimalJSON("MinimalJob"), store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Owner:   "alice",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if result.Job.ID == "" {
		t.Error("job.ID must not be empty")
	}
	if result.Job.FarmID != farmID {
		t.Errorf("job.FarmID = %q, want %q", result.Job.FarmID, farmID)
	}
	if result.Job.Status != store.JobStatusPending {
		t.Errorf("job.Status = %q, want pending", result.Job.Status)
	}
	if len(result.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(result.Steps))
	}
	if len(result.Tasks) != 1 {
		t.Fatalf("expected 1 task (no parameter space), got %d", len(result.Tasks))
	}
}

// ── Priority ≤ 0 falls back to default 50 ────────────────────────────────────

func TestSubmitter_Submit_PriorityDefault(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), minimalJSON("PriorityJob"), store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:   farmID,
		QueueID:  queueID,
		Priority: 0, // should be replaced with 50
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if result.Job.Priority != 50 {
		t.Errorf("priority = %d, want 50 (default)", result.Job.Priority)
	}
}

// ── A queue's priority is the default for a job submitted without one ────────

func TestSubmitter_Submit_PriorityDefaultsToQueuePriority(t *testing.T) {
	tests := []struct {
		name          string
		queuePriority int
		jobPriority   int
		want          int
	}{
		{"queue priority applies when the job names none", 90, 0, 90},
		{"a negative job priority counts as none", 90, -1, 90},
		{"an explicit job priority beats the queue's", 90, 30, 30},
		{"a queue priority of 0 is unset and falls back to 50", 0, 0, 50},
		{"a negative queue priority is unset and falls back to 50", -5, 0, 50},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farmID, queueID := seedSubmitPrereqs(t, st)
			q, err := st.GetQueue(t.Context(), queueID)
			if err != nil {
				t.Fatalf("GetQueue: %v", err)
			}
			q.Priority = tc.queuePriority
			if _, err := st.UpdateQueue(t.Context(), q); err != nil {
				t.Fatalf("UpdateQueue: %v", err)
			}
			sub := openjd.NewSubmitter(st)

			result, err := sub.Submit(t.Context(), minimalJSON("QueuePriorityJob"), store.TemplateFormatJSON,
				openjd.SubmitOptions{FarmID: farmID, QueueID: queueID, Priority: tc.jobPriority})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if result.Job.Priority != tc.want {
				t.Errorf("priority = %d, want %d", result.Job.Priority, tc.want)
			}
		})
	}
}

// getQueueFailStore wraps a store whose GetQueue fails with err.
type getQueueFailStore struct {
	store.Store

	err error
}

func (s getQueueFailStore) GetQueue(context.Context, string) (store.Queue, error) {
	return store.Queue{}, s.err
}

// A queue the store does not know falls back to 50, leaving the create write to
// refuse it; any other lookup failure is returned.
func TestSubmitter_Submit_PriorityQueueLookup(t *testing.T) {
	t.Run("unknown queue gets the default and is left to the create write", func(t *testing.T) {
		st := fake.New()
		farmID, _ := seedSubmitPrereqs(t, st)
		sub := openjd.NewSubmitter(st)

		// The fake does not enforce the queue foreign key the real stores do,
		// so the submission lands; what matters is that the lookup miss is not
		// itself an error.
		result, err := sub.Submit(t.Context(), minimalJSON("NoSuchQueueJob"), store.TemplateFormatJSON,
			openjd.SubmitOptions{FarmID: farmID, QueueID: uuid.NewString()})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if result.Job.Priority != 50 {
			t.Errorf("priority = %d, want 50", result.Job.Priority)
		}
	})

	t.Run("a lookup failure is returned", func(t *testing.T) {
		st := fake.New()
		farmID, queueID := seedSubmitPrereqs(t, st)
		boom := errors.New("store down")
		sub := openjd.NewSubmitter(getQueueFailStore{Store: st, err: boom})

		_, err := sub.Submit(t.Context(), minimalJSON("LookupFailJob"), store.TemplateFormatJSON,
			openjd.SubmitOptions{FarmID: farmID, QueueID: queueID})
		if !errors.Is(err, boom) {
			t.Errorf("error = %v, want it to wrap %v", err, boom)
		}
	})

	t.Run("an explicit priority never reads the queue", func(t *testing.T) {
		st := fake.New()
		farmID, queueID := seedSubmitPrereqs(t, st)
		sub := openjd.NewSubmitter(getQueueFailStore{Store: st, err: errors.New("must not be called")})

		result, err := sub.Submit(t.Context(), minimalJSON("ExplicitPriorityJob"), store.TemplateFormatJSON,
			openjd.SubmitOptions{FarmID: farmID, QueueID: queueID, Priority: 7})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if result.Job.Priority != 7 {
			t.Errorf("priority = %d, want 7", result.Job.Priority)
		}
	})
}

// ── Explicit priority is preserved ───────────────────────────────────────────

func TestSubmitter_Submit_ExplicitPriority(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), minimalJSON("PriJob2"), store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:   farmID,
		QueueID:  queueID,
		Priority: 75,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if result.Job.Priority != 75 {
		t.Errorf("priority = %d, want 75", result.Job.Priority)
	}
}

// ── Multiple steps with dependsOn ─────────────────────────────────────────────

func TestSubmitter_Submit_MultistepWithDependencies(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "MultiStep",
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } }
    },
    {
      "name": "Composite",
      "dependencies": [{ "dependsOn": "Render" }],
      "script": { "actions": { "onRun": { "command": "composite" } } }
    }
  ]
}`
	result, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if len(result.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(result.Steps))
	}

	// First step (Render) has no deps → should be ready.
	renderStep := result.Steps[0]
	if renderStep.Status != store.StepStatusReady {
		t.Errorf("Render step status = %q, want ready", renderStep.Status)
	}

	// Second step (Composite) depends on Render → should be pending.
	compositeStep := result.Steps[1]
	if compositeStep.Status != store.StepStatusPending {
		t.Errorf("Composite step status = %q, want pending", compositeStep.Status)
	}

	// Tasks for Composite should also be pending.
	for _, tk := range result.Tasks {
		if tk.StepID == compositeStep.ID && tk.Status != store.TaskStatusPending {
			t.Errorf("Composite task status = %q, want pending", tk.Status)
		}
	}
}

// ── INT parameter space expands to correct task count ─────────────────────────

func TestSubmitter_Submit_IntParameterSpace(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "FrameJob",
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } },
      "parameterSpace": {
        "taskParameterDefinitions": [
          { "name": "Frame", "type": "INT", "range": ["1","2","3","4","5"] }
        ]
      }
    }
  ]
}`
	result, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(result.Tasks) != 5 {
		t.Errorf("expected 5 tasks, got %d", len(result.Tasks))
	}
}

// ── Invalid template (bad YAML) returns SubmitValidationError ─────────────────

func TestSubmitter_Submit_BadYAML(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	_, err := sub.Submit(t.Context(), ":::not yaml:::", store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected error for bad YAML, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// ── Validation failure (missing specificationVersion) → SubmitValidationError ─

func TestSubmitter_Submit_ValidationError(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	invalid := `{
  "specificationVersion": "wrong-version",
  "name": "BadJob",
  "steps": [
    { "name": "S1", "script": { "actions": { "onRun": { "command": "x" } } } }
  ]
}`
	_, err := sub.Submit(t.Context(), invalid, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// ── Storage location reference to unregistered location → validation error ────

func TestSubmitter_Submit_UnregisteredStorageLocation(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "LocJob",
  "steps": [
    {
      "name": "Step1",
      "script": {
        "actions": {
          "onRun": {
            "command": "cp",
            "args": ["loc://nas_shows/input.ma", "output.ma"]
          }
        }
      }
    }
  ]
}`
	_, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected error for unregistered storage location, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// ── YAML template format is accepted ─────────────────────────────────────────

func TestSubmitter_Submit_YAMLFormat(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	yaml := `
specificationVersion: jobtemplate-2023-09
name: YAMLSubmit
steps:
  - name: Step1
    script:
      actions:
        onRun:
          command: echo
          args: ["hello"]
`
	result, err := sub.Submit(t.Context(), yaml, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("Submit YAML: %v", err)
	}
	if result.Job.TemplateFormat != store.TemplateFormatYAML {
		t.Errorf("template_format = %q, want yaml", result.Job.TemplateFormat)
	}
}

// ── Job-level loc:// ref with no default root → validation error ──────────────

func TestSubmitter_Submit_JobEnvMissingDefaultRoot(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)

	// Location exists but has only a compute-location-specific root, no default.
	if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
		ID:    uuid.NewString(),
		Name:  "job_assets",
		Type:  store.StorageLocationTypeFilesystem,
		Roots: map[string]string{"windows_workers": `Z:\assets`},
	}); err != nil {
		t.Fatalf("CreateStorageLocation: %v", err)
	}

	sub := openjd.NewSubmitter(st)

	// loc:// referenced in a job environment variable (job scope, no affinity).
	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "JobEnvLocJob",
  "jobEnvironments": [
    { "name": "Setup", "variables": { "ASSETS": "loc://job_assets/lib" } }
  ],
  "steps": [
    {
      "name": "Step1",
      "script": { "actions": { "onRun": { "command": "echo", "args": ["hi"] } } }
    }
  ]
}`

	_, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected error: job-level ref to a location with no default root")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

func TestSubmitter_Submit_JobParamDefaultMissingDefaultRoot(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)

	if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
		ID:    uuid.NewString(),
		Name:  "job_assets",
		Type:  store.StorageLocationTypeFilesystem,
		Roots: map[string]string{"windows_workers": `Z:\assets`},
	}); err != nil {
		t.Fatalf("CreateStorageLocation: %v", err)
	}

	sub := openjd.NewSubmitter(st)

	// loc:// referenced in a job parameter default (job scope, no affinity).
	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "JobParamLocJob",
  "parameterDefinitions": [
    { "name": "AssetDir", "type": "STRING", "default": "loc://job_assets/lib" }
  ],
  "steps": [
    {
      "name": "Step1",
      "script": { "actions": { "onRun": { "command": "echo", "args": ["hi"] } } }
    }
  ]
}`

	_, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected error: job-param-default ref to a location with no default root")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

func TestSubmitter_Submit_JobEnvWithDefaultRootOK(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)

	if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
		ID:    uuid.NewString(),
		Name:  "job_assets",
		Type:  store.StorageLocationTypeFilesystem,
		Roots: map[string]string{"default": "/mnt/assets"},
	}); err != nil {
		t.Fatalf("CreateStorageLocation: %v", err)
	}

	sub := openjd.NewSubmitter(st)
	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "JobEnvLocOKJob",
  "jobEnvironments": [
    { "name": "Setup", "variables": { "ASSETS": "loc://job_assets/lib" } }
  ],
  "steps": [
    {
      "name": "Step1",
      "script": { "actions": { "onRun": { "command": "echo", "args": ["hi"] } } }
    }
  ]
}`

	if _, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	}); err != nil {
		t.Fatalf("Submit with default root should succeed: %v", err)
	}
}

// ── Job metadata fields are stored correctly ──────────────────────────────────

func TestSubmitter_Submit_Metadata(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), minimalJSON("MetaJob"), store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:    farmID,
		QueueID:   queueID,
		Owner:     "bob",
		Submitter: "svc-account",
		Project:   "my_project",
		Note:      "first pass",
		Priority:  80,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	j := result.Job
	if j.Owner != "bob" {
		t.Errorf("owner = %q, want bob", j.Owner)
	}
	if j.Submitter != "svc-account" {
		t.Errorf("submitter = %q, want svc-account", j.Submitter)
	}
	if j.Project != "my_project" {
		t.Errorf("project = %q, want my_project", j.Project)
	}
	if j.Note != "first pass" {
		t.Errorf("note = %q, want first pass", j.Note)
	}
	if j.Priority != 80 {
		t.Errorf("priority = %d, want 80", j.Priority)
	}
	if j.CreatedAt.IsZero() {
		t.Error("created_at must not be zero")
	}
	if j.UpdatedAt.Before(time.Now().Add(-5 * time.Second)) {
		t.Error("updated_at seems too old")
	}
}

// ── Parameter binding ─────────────────────────────────────────────────────────

// templateWithParams is a minimal template that declares two job parameters:
// FrameStart (INT, required) and Quality (STRING with default "medium").
const templateWithParams = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "ParamJob",
  "parameterDefinitions": [
    { "name": "FrameStart", "type": "INT" },
    { "name": "Quality", "type": "STRING", "default": "medium" }
  ],
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } }
    }
  ]
}`

// TestSubmitter_Submit_BoundParameters verifies that Submit with valid
// Parameters populates SubmitResult.BoundParameters and applies defaults.
func TestSubmitter_Submit_BoundParameters(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), templateWithParams, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Parameters: map[string]string{
			"FrameStart": "1",
			// Quality is omitted; its default "medium" should be applied.
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if result.BoundParameters == nil {
		t.Fatal("BoundParameters must not be nil")
	}
	if result.BoundParameters["FrameStart"] != "1" {
		t.Errorf("BoundParameters[FrameStart] = %q, want %q", result.BoundParameters["FrameStart"], "1")
	}
	if result.BoundParameters["Quality"] != "medium" {
		t.Errorf("BoundParameters[Quality] = %q, want default %q", result.BoundParameters["Quality"], "medium")
	}
}

// TestSubmitter_Submit_MissingRequiredParam verifies that Submit returns a
// SubmitValidationError when a required parameter has no value and no default.
func TestSubmitter_Submit_MissingRequiredParam(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	_, err := sub.Submit(t.Context(), templateWithParams, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		// FrameStart is required but not provided.
	})
	if err == nil {
		t.Fatal("expected error for missing required parameter, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// TestSubmitter_Submit_InvalidParamValue verifies that Submit returns a
// SubmitValidationError when a provided parameter value fails type validation.
func TestSubmitter_Submit_InvalidParamValue(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	_, err := sub.Submit(t.Context(), templateWithParams, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Parameters: map[string]string{
			"FrameStart": "not-an-int", // INT type — must be an integer
		},
	})
	if err == nil {
		t.Fatal("expected error for invalid INT value, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// TestSubmitter_Submit_UnknownParam verifies that Submit returns a
// SubmitValidationError when an unknown parameter name is provided.
func TestSubmitter_Submit_UnknownParam(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	_, err := sub.Submit(t.Context(), templateWithParams, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Parameters: map[string]string{
			"FrameStart": "1",
			"Unknown":    "value", // not declared in the template
		},
	})
	if err == nil {
		t.Fatal("expected error for unknown parameter, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// TestSubmitter_Submit_PersistedParameters verifies that after a successful
// Submit with caller-supplied parameters, result.Job.Parameters holds the
// fully-bound values (including defaults applied for omitted parameters).
func TestSubmitter_Submit_PersistedParameters(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), templateWithParams, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Parameters: map[string]string{
			"FrameStart": "10",
			// Quality is omitted; default "medium" should be applied.
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// The persisted job row must carry the bound values.
	if result.Job.Parameters == nil {
		t.Fatal("result.Job.Parameters must not be nil after submit with params")
	}
	if result.Job.Parameters["FrameStart"] != "10" {
		t.Errorf("Job.Parameters[FrameStart] = %q, want 10", result.Job.Parameters["FrameStart"])
	}
	if result.Job.Parameters["Quality"] != "medium" {
		t.Errorf("Job.Parameters[Quality] = %q, want default medium", result.Job.Parameters["Quality"])
	}

	// Re-fetch from the store and confirm the values survived the round-trip.
	fetched, err := st.GetJob(t.Context(), result.Job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if fetched.Parameters["FrameStart"] != "10" {
		t.Errorf("fetched Job.Parameters[FrameStart] = %q, want 10", fetched.Parameters["FrameStart"])
	}
	if fetched.Parameters["Quality"] != "medium" {
		t.Errorf("fetched Job.Parameters[Quality] = %q, want medium", fetched.Parameters["Quality"])
	}

	// BoundParameters on the result must also match.
	if result.BoundParameters["FrameStart"] != "10" {
		t.Errorf("BoundParameters[FrameStart] = %q, want 10", result.BoundParameters["FrameStart"])
	}
}

// TestSubmitter_Submit_NoParamsNoBinding verifies that a template with no
// parameterDefinitions succeeds with empty Parameters and returns an empty
// (non-nil) BoundParameters map.
func TestSubmitter_Submit_NoParamsNoBinding(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	result, err := sub.Submit(t.Context(), minimalJSON("NoParamJob"), store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if result.BoundParameters == nil {
		t.Error("BoundParameters must not be nil even when template has no parameters")
	}
	if len(result.BoundParameters) != 0 {
		t.Errorf("BoundParameters = %v, want empty map", result.BoundParameters)
	}
}

// ── {{Param.*}} resolved in parameter space before expansion ─────────────────

// TestSubmitter_Submit_ParamInRangeExpr verifies that a step whose INT range
// expression contains {{Param.*}} references is resolved against bound job
// parameters before expansion, producing the correct number of tasks.
func TestSubmitter_Submit_ParamInRangeExpr(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	// StartFrame=1, EndFrame=3 → "1-3" → frames 1, 2, 3 → 3 tasks
	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "FrameRangeParamJob",
  "parameterDefinitions": [
    { "name": "StartFrame", "type": "INT" },
    { "name": "EndFrame",   "type": "INT" }
  ],
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } },
      "parameterSpace": {
        "taskParameterDefinitions": [
          { "name": "Frame", "type": "INT", "range": "{{Param.StartFrame}}-{{Param.EndFrame}}" }
        ]
      }
    }
  ]
}`
	result, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
		Parameters: map[string]string{
			"StartFrame": "1",
			"EndFrame":   "3",
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(result.Tasks) != 3 {
		t.Errorf("expected 3 tasks (frames 1–3), got %d", len(result.Tasks))
	}
	// Verify the task parameters carry the resolved per-frame integer values.
	wantFrames := map[string]bool{"1": true, "2": true, "3": true}
	for _, tk := range result.Tasks {
		frame, ok := tk.Parameters["Frame"]
		if !ok {
			t.Errorf("task %q has no Frame parameter", tk.Name)
			continue
		}
		if !wantFrames[frame] {
			t.Errorf("unexpected Frame value %q in task %q", frame, tk.Name)
		}
		delete(wantFrames, frame)
	}
	for f := range wantFrames {
		t.Errorf("Frame=%q was not produced by any task", f)
	}
}

// TestSubmitter_Submit_ParamInRangeExpr_IsNotCappedAt1024 pins Template
// Schemas §3.4: the number of values an <IntRangeExpr> expands to is not
// constrained by the specification, so a parameterized range resolving to
// "1-2000" is accepted and makes 2000 tasks. The 1024 maximum bounds only the
// <IntRangeList> form.
func TestSubmitter_Submit_ParamInRangeExpr_IsNotCappedAt1024(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	res, err := sub.Submit(t.Context(), paramRangeTemplate, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:     farmID,
		QueueID:    queueID,
		Parameters: map[string]string{"Start": "1", "End": "2000"},
	})
	if err != nil {
		t.Fatalf("Submit() error = %v, want a 2000-value range expression accepted", err)
	}
	if len(res.Tasks) != 2000 {
		t.Errorf("got %d tasks, want 2000", len(res.Tasks))
	}
}

// TestSubmitter_Submit_ParamInRangeExpr_ExceedsTaskLimit verifies that a
// parameterized range cannot smuggle past the bound that does apply to it: the
// range still contains {{...}} at template-validation time, so the resolved
// space must be bounded at submission. Start=1, End=2000000 resolves to two
// million values, past maxTasksPerStep (1,000,000).
func TestSubmitter_Submit_ParamInRangeExpr_ExceedsTaskLimit(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	_, err := sub.Submit(t.Context(), paramRangeTemplate, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:     farmID,
		QueueID:    queueID,
		Parameters: map[string]string{"Start": "1", "End": "2000000"},
	})
	if err == nil {
		t.Fatal("expected SubmitValidationError for a resolved range past the task limit, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// paramRangeTemplate is a one-step job whose INT task parameter's range is
// built from two job parameters.
const paramRangeTemplate = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "ParamRangeJob",
  "parameterDefinitions": [
    { "name": "Start", "type": "INT" },
    { "name": "End",   "type": "INT" }
  ],
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } },
      "parameterSpace": {
        "taskParameterDefinitions": [
          { "name": "Frame", "type": "INT", "range": "{{Param.Start}}-{{Param.End}}" }
        ]
      }
    }
  ]
}`

// TestSubmitter_Submit_ParamInRangeExpr_UnknownParam verifies that a step
// whose range expression references an undeclared job parameter produces a
// SubmitValidationError (HTTP 422-class).
func TestSubmitter_Submit_ParamInRangeExpr_UnknownParam(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "MissingParamJob",
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } },
      "parameterSpace": {
        "taskParameterDefinitions": [
          { "name": "Frame", "type": "INT", "range": "{{Param.Missing}}-5" }
        ]
      }
    }
  ]
}`
	_, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err == nil {
		t.Fatal("expected SubmitValidationError for unknown {{Param.Missing}}, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Errorf("expected SubmitValidationError, got %T: %v", err, err)
	}
}

// ── SubmitOptions.Name override ───────────────────────────────────────────────

func TestSubmit_NameOverride(t *testing.T) {
	// Arrange a submitter + farm/queue as the existing submit tests do.
	st := fake.New()
	sub := openjd.NewSubmitter(st)
	farmID, queueID := seedSubmitPrereqs(t, st) // reuse the file's existing helper

	tmpl := `specificationVersion: jobtemplate-2023-09
name: TemplateName
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: echo
          args: ["hi"]`

	// With an explicit Name, the job uses it.
	res, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID, Name: "My Job 2026",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res.Job.Name != "My Job 2026" {
		t.Fatalf("Name = %q, want override", res.Job.Name)
	}

	// Without a Name, it falls back to the template's name.
	res2, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("submit2: %v", err)
	}
	if res2.Job.Name != "TemplateName" {
		t.Fatalf("Name = %q, want template fallback", res2.Job.Name)
	}
}

func TestSubmitter_Submit_ChunkBoundsDerived(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	template := `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "BoundsJob",
  "extensions": ["TASK_CHUNKING", "SQI_CHUNK_BOUNDS"],
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } },
      "parameterSpace": {
        "taskParameterDefinitions": [
          { "name": "Frame", "type": "CHUNK[INT]", "range": "1-10",
            "chunks": { "defaultTaskCount": 10, "rangeConstraint": "CONTIGUOUS" } }
        ]
      }
    }
  ]
}`
	result, err := sub.Submit(t.Context(), template, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:  farmID,
		QueueID: queueID,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(result.Tasks) != 1 {
		t.Fatalf("expected 1 task (chunk of 10), got %d", len(result.Tasks))
	}
	got := result.Tasks[0].Parameters
	if got["Frame.Start"] != "1" {
		t.Errorf("Frame.Start = %q, want 1", got["Frame.Start"])
	}
	if got["Frame.End"] != "10" {
		t.Errorf("Frame.End = %q, want 10", got["Frame.End"])
	}
}

// ── Cross-job dependencies (SubmitOptions.DependsOn) ───────────────────────────

// submitFixture bundles a Submitter over a fake store with a seeded farm/queue
// and a reusable minimal template, for tests that only care about job-level
// behavior (not step/task shape).
type submitFixture struct {
	submitter *openjd.Submitter
	store     *fake.Store
	farmID    string
	queueID   string
	template  string
	format    store.TemplateFormat
}

// newSubmitFixture returns a submitFixture backed by a fresh fake store.
func newSubmitFixture(t *testing.T) submitFixture {
	t.Helper()
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	return submitFixture{
		submitter: openjd.NewSubmitter(st),
		store:     st,
		farmID:    farmID,
		queueID:   queueID,
		template:  minimalJSON("DepsJob-" + uuid.NewString()[:8]),
		format:    store.TemplateFormatJSON,
	}
}

// finishUpstream drives the one-task job up (a minimalJSON submission) to the
// terminal status want, completed or failed, through the store writes a worker
// report and the scheduler's completion path make: the task is leased and
// started, then reported succeeded, or failed (RecordTaskFailure, which closes
// the running attempt as failed, then CompleteTaskAttempt, which moves the task
// to failed, as a worker-reported failure does), and its step and the job are
// finalized. A dependent submitted afterwards sees the upstream the way it
// would in production.
func finishUpstream(t *testing.T, st store.Store, up *openjd.SubmitResult, want store.JobStatus) {
	t.Helper()
	ctx := t.Context()
	if len(up.Tasks) != 1 {
		t.Fatalf("upstream has %d tasks, want 1", len(up.Tasks))
	}
	task := up.Tasks[0]
	now := time.Now().UTC()
	attempt := storetest.Running(t, st, store.LeaseRequest{TaskID: task.ID, WorkerID: "worker-1"})
	taskStatus, wantStep := store.TaskStatusSucceeded, store.StepStatusCompleted
	if want == store.JobStatusFailed {
		taskStatus, wantStep = store.TaskStatusFailed, store.StepStatusFailed
		// nil, "", "" are the exit code, session ID and message; each left empty
		// leaves the attempt's value unchanged.
		if _, err := st.RecordTaskFailure(ctx, attempt.ID, task.ID, nil, "", "", false, store.ExclusionPolicy{}, now); err != nil {
			t.Fatalf("RecordTaskFailure: %v", err)
		}
	}
	storetest.Complete(t, st, attempt, taskStatus)
	if got, _, err := st.FinalizeStep(ctx, task.StepID, now); err != nil || got != wantStep {
		t.Fatalf("FinalizeStep = (%q, %v), want %q", got, err, wantStep)
	}
	if got, _, err := st.FinalizeJob(ctx, up.Job.ID, now); err != nil || got != want {
		t.Fatalf("FinalizeJob = (%q, %v), want %q", got, err, want)
	}
}

func TestSubmit_DependsOn_BlocksWhenUpstreamPending(t *testing.T) {
	ctx := context.Background()
	f := newSubmitFixture(t)

	// Upstream job, left pending.
	up, err := f.submitter.Submit(ctx, f.template, f.format,
		openjd.SubmitOptions{FarmID: f.farmID, QueueID: f.queueID})
	if err != nil {
		t.Fatal(err)
	}

	res, err := f.submitter.Submit(ctx, f.template, f.format, openjd.SubmitOptions{
		FarmID: f.farmID, QueueID: f.queueID, DependsOn: []string{up.Job.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.Status != store.JobStatusBlocked {
		t.Fatalf("status = %q, want blocked", res.Job.Status)
	}
	for _, tk := range res.Tasks {
		if tk.Status != store.TaskStatusPending {
			t.Fatalf("task %s status = %q, want pending (held)", tk.Name, tk.Status)
		}
	}
	ids, err := f.store.ListJobDependencyIDs(ctx, res.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != up.Job.ID {
		t.Fatalf("edges = %v, want [%s]", ids, up.Job.ID)
	}
}

func TestSubmit_DependsOn_RunsWhenUpstreamAlreadyCompleted(t *testing.T) {
	ctx := context.Background()
	f := newSubmitFixture(t)

	up, err := f.submitter.Submit(ctx, f.template, f.format,
		openjd.SubmitOptions{FarmID: f.farmID, QueueID: f.queueID})
	if err != nil {
		t.Fatal(err)
	}
	finishUpstream(t, f.store, up, store.JobStatusCompleted)

	res, err := f.submitter.Submit(ctx, f.template, f.format, openjd.SubmitOptions{
		FarmID: f.farmID, QueueID: f.queueID, DependsOn: []string{up.Job.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.Status != store.JobStatusPending {
		t.Fatalf("status = %q, want pending (upstream already done)", res.Job.Status)
	}
}

func TestSubmit_DependsOn_Rejections(t *testing.T) {
	ctx := context.Background()
	f := newSubmitFixture(t)

	// (a) missing upstream
	_, err := f.submitter.Submit(ctx, f.template, f.format, openjd.SubmitOptions{
		FarmID: f.farmID, QueueID: f.queueID, DependsOn: []string{"does-not-exist"},
	})
	var ve *openjd.SubmitValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("missing upstream: got %v, want validation error", err)
	}

	// (b) already-failed upstream
	up, err := f.submitter.Submit(ctx, f.template, f.format,
		openjd.SubmitOptions{FarmID: f.farmID, QueueID: f.queueID})
	if err != nil {
		t.Fatal(err)
	}
	finishUpstream(t, f.store, up, store.JobStatusFailed)
	_, err = f.submitter.Submit(ctx, f.template, f.format, openjd.SubmitOptions{
		FarmID: f.farmID, QueueID: f.queueID, DependsOn: []string{up.Job.ID},
	})
	if !errors.As(err, &ve) {
		t.Fatalf("failed upstream: got %v, want validation error", err)
	}
}

// ── Submit-time expression re-check ─────────────────────────────────────────
//
// The tests below cover what Submit does for an EXPR template and for a
// template without EXPR: the phase-2 re-check with concrete parameters
// surfaces as a SubmitValidationError, and without the extension declared the
// same call site rejects nothing, even when a job parameter used in a format
// string is submitted as "0". The white-box tests of the same wiring are in
// submit_exprcheck_test.go.

// TestSubmitter_Submit_EXPRTemplateRejectedByPhase2Recheck drives a
// division-by-zero template through the public Submit API and asserts the
// rejection comes from the submit-time expression re-check with concrete
// parameters (Param.N bound to "0", which only phase 2 can see).
func TestSubmitter_Submit_EXPRTemplateRejectedByPhase2Recheck(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	const tmpl = `
specificationVersion: jobtemplate-2023-09
extensions:
- EXPR
name: ExprTestJob
parameterDefinitions:
- name: N
  type: INT
steps:
- name: Step1
  script:
    actions:
      onRun:
        command: echo
        args:
        - "{{ 10 / Param.N }}"
`
	_, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID:     farmID,
		QueueID:    queueID,
		Parameters: map[string]string{"N": "0"},
	})
	if err == nil {
		t.Fatal("expected an error for an EXPR template dividing by a zero-valued parameter, got nil")
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Fatalf("expected SubmitValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("expected the phase-2 division-by-zero rejection; got: %v", err)
	}
	if !strings.Contains(err.Error(), "expression re-check with concrete parameters") {
		t.Fatalf("expected the rejection to come from the submit-time re-check, "+
			"not from phase 1 (which cannot see Param.N's value); got: %v", err)
	}
}

// TestSubmitter_Submit_ParamZeroWithoutEXPRUnaffected confirms the
// checkExpressionsAtSubmit call site does not change behavior for a template
// that does not declare EXPR: a job parameter referenced in a base-spec
// format string and submitted as "0" (the value that trips the
// division-by-zero check under EXPR) must submit normally, because
// checkTemplateExpressions does nothing without the EXPR extension declared.
func TestSubmitter_Submit_ParamZeroWithoutEXPRUnaffected(t *testing.T) {
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)

	const tmpl = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "NoExprTestJob",
  "parameterDefinitions": [
    {"name": "N", "type": "INT"}
  ],
  "steps": [
    {
      "name": "Step1",
      "script": {
        "actions": {
          "onRun": {"command": "echo", "args": ["{{Param.N}}"]}
        }
      }
    }
  ]
}`
	result, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatJSON, openjd.SubmitOptions{
		FarmID:     farmID,
		QueueID:    queueID,
		Parameters: map[string]string{"N": "0"},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if result.BoundParameters["N"] != "0" {
		t.Errorf("BoundParameters[N] = %q, want %q", result.BoundParameters["N"], "0")
	}
}

// ── Declared extensions persisted on the job row (migration 00027) ───────────

// TestSubmit_RecordsDeclaredExtensions pins that submission writes the parsed
// extension list onto the job row. Submission is where the list is known
// exactly: the document is decoded and every name validated against the
// registry, so a declaration spelled with a JSON escape is the same value as a
// plain one.
//
// The scheduler reads it for each ready step of a lease request to decide
// whether a job needs a worker capable of phase-3 expression evaluation. Scanning the
// raw template for the bytes "EXPR" would be wrong in both directions, as the
// escaped and HOUDINI_EXPR_CACHE cases below show.
func TestSubmit_RecordsDeclaredExtensions(t *testing.T) {
	tests := []struct {
		name string
		tmpl string
		want []string
	}{
		{
			name: "no extensions declared is RECORDED, not absent",
			tmpl: minimalJSON("NoExtensions"),
			want: []string{},
		},
		{
			name: "EXPR declared",
			tmpl: `{
  "specificationVersion": "jobtemplate-2023-09",
  "extensions": ["EXPR"],
  "name": "DeclaresEXPR",
  "steps": [
    {"name": "Step1", "script": {"actions": {"onRun": {"command": "echo"}}}}
  ]
}`,
			want: []string{"EXPR"},
		},
		{
			name: "an escaped declaration the raw bytes do not contain",
			tmpl: `{
  "specificationVersion": "jobtemplate-2023-09",
  "extensions": ["\u0045XPR"],
  "name": "EscapedEXPR",
  "steps": [
    {"name": "Step1", "script": {"actions": {"onRun": {"command": "echo"}}}}
  ]
}`,
			want: []string{"EXPR"},
		},
		{
			name: "another extension, and the bytes EXPR elsewhere",
			tmpl: `{
  "specificationVersion": "jobtemplate-2023-09",
  "extensions": ["TASK_CHUNKING"],
  "name": "ChunkingOnly",
  "description": "writes to HOUDINI_EXPR_CACHE",
  "steps": [
    {"name": "Step1", "script": {"actions": {"onRun": {"command": "echo"}}}}
  ]
}`,
			want: []string{"TASK_CHUNKING"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farmID, queueID := seedSubmitPrereqs(t, st)
			res, err := openjd.NewSubmitter(st).Submit(
				t.Context(), tc.tmpl, store.TemplateFormatJSON,
				openjd.SubmitOptions{FarmID: farmID, QueueID: queueID, Owner: "alice"},
			)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}

			stored, err := st.GetJob(t.Context(), res.Job.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			for label, job := range map[string]store.Job{"SubmitResult": res.Job, "GetJob": stored} {
				if !job.ExtensionsRecorded {
					t.Fatalf("%s: ExtensionsRecorded = false; a submitted job always knows "+
						"what it declared, and 'not recorded' is reserved for rows written "+
						"before the column existed", label)
				}
				if !slices.Equal(job.DeclaredExtensions, tc.want) {
					t.Fatalf("%s: DeclaredExtensions = %#v, want %#v",
						label, job.DeclaredExtensions, tc.want)
				}
			}
		})
	}
}

func TestSubmit_RecordsEstimateAndProduct(t *testing.T) {
	st := fake.New()
	sub := openjd.NewSubmitter(st)
	farmID, queueID := seedSubmitPrereqs(t, st)

	tmpl := `specificationVersion: jobtemplate-2023-09
name: Est
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: echo
          args: ["hi"]`
	est := 3600
	res, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID,
		EstimatedSeconds: &est, ProductName: "script", ProductVersion: "1.2.0",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	stored, err := st.GetJob(t.Context(), res.Job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	for label, j := range map[string]store.Job{"returned": res.Job, "stored": stored} {
		if j.EstimatedSeconds == nil || *j.EstimatedSeconds != 3600 {
			t.Errorf("%s EstimatedSeconds = %v, want 3600", label, j.EstimatedSeconds)
		}
		if j.ProductName != "script" || j.ProductVersion != "1.2.0" {
			t.Errorf("%s product = %q %q", label, j.ProductName, j.ProductVersion)
		}
	}
}

// ── Submitting paused (SubmitOptions.Paused) ──────────────────────────────────

func TestSubmit_Paused(t *testing.T) {
	cases := []struct {
		name      string
		paused    bool
		upstream  store.JobStatus // "" = no dependency
		wantJob   store.JobStatus
		wantHold  bool
		wantTasks store.TaskStatus
	}{
		{"paused, no dependency", true, "", store.JobStatusPaused, false, store.TaskStatusReady},
		{"paused, upstream pending", true, store.JobStatusPending, store.JobStatusPaused, true, store.TaskStatusPending},
		{"paused, upstream completed", true, store.JobStatusCompleted, store.JobStatusPaused, false, store.TaskStatusReady},
		{"not paused, upstream pending", false, store.JobStatusPending, store.JobStatusBlocked, true, store.TaskStatusPending},
		{"not paused, upstream completed", false, store.JobStatusCompleted, store.JobStatusPending, false, store.TaskStatusReady},
		{"not paused, no dependency", false, "", store.JobStatusPending, false, store.TaskStatusReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newSubmitFixture(t)
			opts := openjd.SubmitOptions{FarmID: f.farmID, QueueID: f.queueID, Paused: tc.paused}
			if tc.upstream != "" {
				up, err := f.submitter.Submit(ctx, f.template, f.format,
					openjd.SubmitOptions{FarmID: f.farmID, QueueID: f.queueID})
				if err != nil {
					t.Fatal(err)
				}
				if tc.upstream == store.JobStatusCompleted {
					finishUpstream(t, f.store, up, store.JobStatusCompleted)
				}
				opts.DependsOn = []string{up.Job.ID}
			}
			res, err := f.submitter.Submit(ctx, f.template, f.format, opts)
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.store.GetJob(ctx, res.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantJob || got.DependencyHold != tc.wantHold {
				t.Fatalf("job = %q hold=%v, want %q hold=%v", got.Status, got.DependencyHold, tc.wantJob, tc.wantHold)
			}
			for _, tk := range res.Tasks {
				if tk.Status != tc.wantTasks {
					t.Fatalf("task %s = %q, want %q", tk.Name, tk.Status, tc.wantTasks)
				}
			}
		})
	}
}

// ── labels ────────────────────────────────────────────────────────────────────

// TestSubmit_PassesLabelsToTheStore pins that SubmitOptions.Labels and
// LabelsProduct reach the one JobSubmission Submit writes, and that the job
// returned carries the labels the store resolved.
func TestSubmit_PassesLabelsToTheStore(t *testing.T) {
	inner := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, inner)
	for _, name := range []string{"maya", "lighting"} {
		if _, err := inner.CreateLabel(t.Context(), store.Label{Name: name, Color: "blue"}); err != nil {
			t.Fatalf("CreateLabel %s: %v", name, err)
		}
	}
	if _, err := inner.SetProductLabels(t.Context(), "maya-render", []string{"maya"}); err != nil {
		t.Fatalf("SetProductLabels: %v", err)
	}
	st := &submitSpy{Store: inner}

	result, err := openjd.NewSubmitter(st).Submit(t.Context(), minimalJSON("LabeledJob"), store.TemplateFormatJSON,
		openjd.SubmitOptions{
			FarmID: farmID, QueueID: queueID,
			Labels: []string{"Lighting"}, LabelsProduct: "maya-render",
		})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got := st.lastSubmission.Labels; !slices.Equal(got, []string{"Lighting"}) {
		t.Errorf("JobSubmission.Labels = %v, want [Lighting]", got)
	}
	if got := st.lastSubmission.LabelsProduct; got != "maya-render" {
		t.Errorf("JobSubmission.LabelsProduct = %q, want maya-render", got)
	}
	var names []string
	for _, l := range result.Job.Labels {
		names = append(names, l.Name)
	}
	if !slices.Equal(names, []string{"lighting", "maya"}) {
		t.Errorf("result job labels = %v, want [lighting maya]", names)
	}
}

// TestSubmit_LabelErrorsStayMatchable pins that the store's label refusals
// come back from Submit matchable, so the API can answer them as a 400 rather
// than a 500, and that neither is dressed as a template validation error.
func TestSubmit_LabelErrorsStayMatchable(t *testing.T) {
	inner := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, inner)
	sub := openjd.NewSubmitter(inner)

	_, err := sub.Submit(t.Context(), minimalJSON("UnknownLabelJob"), store.TemplateFormatJSON,
		openjd.SubmitOptions{FarmID: farmID, QueueID: queueID, Labels: []string{"nope", "gone"}})
	unknown, ok := errors.AsType[*store.UnknownLabelsError](err)
	if !ok {
		t.Fatalf("Submit error = %v, want an *store.UnknownLabelsError", err)
	}
	if !slices.Equal(unknown.Names, []string{"nope", "gone"}) {
		t.Errorf("unknown names = %v, want [nope gone]", unknown.Names)
	}
	if _, isValidation := errors.AsType[*openjd.SubmitValidationError](err); isValidation {
		t.Errorf("Submit error %v is a SubmitValidationError, want only the label error", err)
	}

	tooMany := make([]string, store.MaxLabelsPerJob+1)
	for i := range tooMany {
		tooMany[i] = "label-" + string(rune('a'+i))
	}
	_, err = sub.Submit(t.Context(), minimalJSON("TooManyLabelsJob"), store.TemplateFormatJSON,
		openjd.SubmitOptions{FarmID: farmID, QueueID: queueID, Labels: tooMany})
	if !errors.Is(err, store.ErrTooManyLabels) {
		t.Fatalf("Submit error = %v, want store.ErrTooManyLabels", err)
	}

	page, err := inner.ListJobs(t.Context(), store.ListJobsOptions{Pagination: store.Pagination{Limit: 10}})
	if err != nil || page.Total != 0 {
		t.Fatalf("jobs after refused submissions = %d (%v), want 0", page.Total, err)
	}
}
