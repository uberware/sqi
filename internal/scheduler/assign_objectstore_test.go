// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// objectStoreTemplate is a job with one PATH parameter, a job environment
// that sets SCENE to env, and a step whose one onRun argument is arg. A
// non-empty deliveries is the job's SQI_PATH_TRANSLATION delivery list;
// empty leaves the extension out, so the default deliveries apply.
func objectStoreTemplate(deliveries, arg, env string) string {
	ext := ""
	if deliveries != "" {
		ext = fmt.Sprintf("extensions: [ SQI_PATH_TRANSLATION ]\nSQI_PATH_TRANSLATION: { deliveries: [ %s ] }\n", deliveries)
	}
	return fmt.Sprintf(`specificationVersion: jobtemplate-2023-09
name: ObjectStoreJob
%sparameterDefinitions:
  - { name: Scene, type: PATH, default: "/unused" }
jobEnvironments:
  - { name: Env, variables: { SCENE: "%s" } }
steps:
  - name: Render
    script: { actions: { onRun: { command: render, args: [ "%s" ] } } }
`, ext, env, arg)
}

// TestBuildAssignPayload_LocURIToObjectStore pins which assignments are
// refused for an object-store path the worker cannot open: only a loc://
// reference that resolves to an s3:// root, in a job without stage_locally.
// An s3:// URI the template or a parameter spells out itself is ordinary
// path text (OpenJD passes an unmapped URI through), so it is never refused.
func TestBuildAssignPayload_LocURIToObjectStore(t *testing.T) {
	const want = `resolved path "s3://studio-bucket/shows/scene.hip" is an object-store URI but stage_locally is not enabled for this job; ` +
		`enable the SQI_PATH_TRANSLATION stage_locally delivery or use a filesystem/mounted root`
	const ref = "loc://shows/scene.hip"
	tests := []struct {
		name       string
		deliveries string // the SQI_PATH_TRANSLATION deliveries; "" for the defaults
		arg, env   string // the onRun argument and the job environment's SCENE
		jobParams  map[string]string
		taskParams map[string]string
		roots      map[string]string
		wantArg    string // the resolved onRun argument; "" when the build must fail
	}{
		{
			name:  "loc arg resolves to the worker's s3 root",
			arg:   ref,
			roots: map[string]string{"default": "/nas/shows", "onprem": "s3://studio-bucket/shows"},
		},
		{
			name:       "loc arg resolves to an s3 default root",
			deliveries: "swap_in_place",
			arg:        ref,
			roots:      map[string]string{"default": "s3://studio-bucket/shows"},
		},
		{
			name:      "loc job parameter resolves to an s3 root",
			arg:       "{{Param.Scene}}",
			jobParams: map[string]string{"Scene": ref},
			roots:     map[string]string{"default": "s3://studio-bucket/shows"},
		},
		{
			name:       "loc task parameter resolves to an s3 root",
			arg:        "x",
			taskParams: map[string]string{"Frame": ref},
			roots:      map[string]string{"default": "s3://studio-bucket/shows"},
		},
		{
			name:  "loc environment variable resolves to an s3 root",
			arg:   "x",
			env:   ref,
			roots: map[string]string{"default": "s3://studio-bucket/shows"},
		},
		{
			name:       "stage_locally lets an s3 root through",
			deliveries: "stage_locally",
			arg:        ref,
			roots:      map[string]string{"default": "/nas/shows", "onprem": "s3://studio-bucket/shows"},
			wantArg:    "s3://studio-bucket/shows/scene.hip",
		},
		{
			name:    "loc arg resolves to a filesystem root",
			arg:     ref,
			roots:   map[string]string{"default": "s3://studio-bucket/shows", "onprem": "/nas/shows"},
			wantArg: "/nas/shows/scene.hip",
		},
		{
			name:    "a literal s3 URI is not refused",
			arg:     "s3://studio-bucket/shows/scene.hip",
			roots:   map[string]string{"default": "s3://studio-bucket/shows"},
			wantArg: "s3://studio-bucket/shows/scene.hip",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
				ID: uuid.NewString(), Name: "shows", Roots: tc.roots,
			}); err != nil {
				t.Fatalf("CreateStorageLocation: %v", err)
			}
			tmpl := objectStoreTemplate(tc.deliveries, tc.arg, tc.env)
			task, worker, job, step, queue := buildFixture(t, tmpl, store.TemplateFormatYAML, "Render")
			job.Parameters = tc.jobParams
			if tc.taskParams != nil {
				task.Parameters = tc.taskParams
			}

			data, err := BuildAssignPayload(t.Context(), task, worker, job, step, queue, uuid.NewString(), st)
			if tc.wantArg == "" {
				if err == nil {
					t.Fatal("BuildAssignPayload succeeded; want the unstaged object-store error")
				}
				if _, ok := errors.AsType[*unstagedObjectStoreError](err); !ok {
					t.Fatalf("error %v is not an *unstagedObjectStoreError", err)
				}
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to contain %q", err, want)
				}
				if got := classifyAssignFailure(err); got != assignFailsTask {
					t.Errorf("classifyAssignFailure = %d, want assignFailsTask (%d)", got, assignFailsTask)
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildAssignPayload: %v", err)
			}
			var msg protocol.AssignMsg
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if msg.OnRun == nil || len(msg.OnRun.Args) == 0 || msg.OnRun.Args[0] != tc.wantArg {
				t.Errorf("OnRun = %+v, want args[0] %q", msg.OnRun, tc.wantArg)
			}
		})
	}
}
