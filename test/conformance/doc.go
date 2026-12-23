// SPDX-License-Identifier: AGPL-3.0-or-later

// Package conformance runs the official OpenJD conformance test suite
// (https://github.com/OpenJobDescription/openjd-specifications) against
// sqi's internal/openjd implementation.
//
// The suite is supplied by a pinned git submodule under third_party/ rather
// than vendored, because it is licensed CC BY-ND 4.0: verbatim redistribution
// is permitted but modified copies are not, and this repo's mandatory SPDX
// header would make every vendored fixture a derivative work.
//
// # File layout
//
// Only suite_test.go and chunkingjobs_test.go, which read the real fixture
// tree, carry the `conformance` build tag, because only they need the
// submodule present. Everything else is untagged, so the harness's own unit
// tests run under `make test` and count toward coverage.
//
// The job-execution fixtures in base/jobs, EXPR/jobs and FEATURE_BUNDLE_1/jobs
// need a real server and real workers, so the test that runs them,
// TestConformance_JobFixtures, lives in test/integration
// (conformance_jobs_test.go, build tags `integration` and `conformance`) and
// runs with `make test-conformance-jobs`.
// What it decodes, waits on and scores with is here, untagged: jobfixture.go,
// jobrun.go, jobscore.go and jobbaseline.go, with baseline-jobs.txt.
package conformance
