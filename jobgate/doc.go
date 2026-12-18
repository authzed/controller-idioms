// Package jobgate holds steps back until a Job has run, such as a data
// migration that must finish before a rollout. Gate.Around guards the steps:
// it runs a Job for a target hash when none carries that hash (applying it,
// deleting the others, and polling), waits while that Job is pending, and
// runs the steps once it completes or once New's done func reports true.
// When the steps continue, it deletes the Jobs for other hashes and the pods
// of Jobs that no longer exist.
//
// The record that the work ran belongs on the object the Job gates, not on
// the Job, which can be deleted or expire. The guarded steps record the
// target hash there, for example as an annotation on the Deployment a
// migration gates, and done reads it back, so later passes run the steps
// without a Job. The gate deletes the completed Job only on a pass where
// done already reports true, because done reads a cache that can see the
// Job's deletion before the record; until then it keeps the Job. Either
// way the cleanup continues, so done never holds up the steps after Around.
//
// Example shows a migration Job gating a rollout over three passes: the
// first starts the Job and requeues; the second, after the Job completes,
// rolls out, records the version on the Deployment, and keeps the Job; and
// the third sees the record, rolls out, and deletes the Job.
// ExampleGate_failed shows a failed Job running OnFailed.
package jobgate
