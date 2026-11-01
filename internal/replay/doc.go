// Package replay carries system-level changes of an old workspace container
// into a container of a new base image across an environment epoch
// (docs/plans/261102-cross-epoch-replay.md).
//
// The base image stores a baseline manifest (BaselinePath) produced by
// CollectorScript at build time. Prepare runs the same collector in the old
// container, obtains the old base's baseline (from the container's own
// manifest, or by collecting a throwaway container of the old base image,
// pulling it if needed), diffs and filters, and returns a Plan; ConfirmText
// renders the confirmation. Run replays the plan into the new container
// (apt install/remove by name with the new base's versions, npm/pip with the
// recorded versions and a latest-version fallback, copies of unowned new
// files under /usr/local and /opt), backs up report-only files to
// Dir(StateDir(), id12)/<timestamp>/, verifies the result and returns the
// four-group Report. Progress is journaled in Dir/journal.json; a rerun
// resumes it.
//
// Wiring into the cross-epoch upgrade (the single function the container
// replacement work isolates for this path):
//
//	d := replay.CLI{Bin: dockerBin}
//	dir := replay.Dir(paths.StateDir(), id[:12])
//	// 1. Old container running (start it if stopped). Resume or plan.
//	var plan *replay.Plan
//	if j, err := replay.LoadJournal(dir); err == nil && j != nil && j.Source == old.ID {
//		plan = j.Plan // interrupted replay: no new confirmation needed
//	} else {
//		plan, err = replay.Prepare(ctx, replay.PlanInput{Docker: d, Source: old.ID,
//			BaseImage: st.BaseImage, BaseImageID: <old generation's base image ID>, Progress: w})
//		// 2. Confirm: replay.ConfirmText(plan, name, from, to) + replay.ConfirmQuestion
//		//    (non-interactive requires --yes).
//	}
//	// 3. Create and start the new container from the new image; the old
//	//    container keeps running (Run reads it through docker exec).
//	// 4. Replay and show the report.
//	rep, err := replay.Run(ctx, replay.RunInput{Docker: d, Plan: plan, Source: old.ID,
//		Target: candidate.ID, Dir: dir, Progress: w})
//	fmt.Fprint(w, rep.String())
//	// 5. Only when err == nil && rep.OK(): remove the old container. Otherwise
//	//    keep the old container, the candidate and the journal and fail with
//	//    "rerun `agentbox upgrade`"; the rerun calls Run again with the same
//	//    Source (a different Target restarts the in-container steps).
//
// The replay runs as root in the new container and needs the network for
// apt-get update and npm/pip; under a restricted network grant those items
// are reported as failed with their retry commands.
package replay
