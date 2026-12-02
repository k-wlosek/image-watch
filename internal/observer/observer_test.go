package observer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/k-wlosek/image-watch/internal/event"
	"github.com/k-wlosek/image-watch/internal/image"
	"github.com/k-wlosek/image-watch/internal/policy"
	"github.com/k-wlosek/image-watch/internal/registry"
	iwruntime "github.com/k-wlosek/image-watch/internal/runtime"
	"github.com/k-wlosek/image-watch/internal/state"
)

func container(name, imageRef, imageID string, platform image.Platform) iwruntime.ContainerObservation {
	return containerLabeled(name, imageRef, imageID, platform, nil)
}

func containerLabeled(name, imageRef, imageID string, platform image.Platform, labels map[string]string) iwruntime.ContainerObservation {
	ref, err := image.ParseReference(imageRef)
	if err != nil {
		panic(err)
	}
	return iwruntime.ContainerObservation{
		Runtime:   "docker",
		ID:        imageID + "-" + name,
		Name:      name,
		Image:     ref,
		Digest:    imageID,
		Platform:  platform,
		Labels:    labels,
		CreatedAt: time.Unix(0, 0),
	}
}

func newTestObserver(rt *fakeRuntime, reg *fakeRegistry) *Observer {
	fixedNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	return &Observer{
		Runtime:       rt,
		Registries:    func(string) registry.Registry { return reg },
		Store:         state.NewMemoryStore(),
		DefaultPolicy: policy.Default(),
		Now:           func() time.Time { return fixedNow },
	}
}

func findEvent(events []event.Event, t event.Type) *event.Event {
	for i := range events {
		if events[i].Type == t {
			return &events[i]
		}
	}
	return nil
}

func TestResultCarriesRunningAndServedDigests(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("web1", "ghcr.io/acme/foo:1.2.3", "sha256:local-running", plat),
		container("web2", "ghcr.io/acme/foo:1.2.3", "sha256:local-running", plat),
	}}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:registry-served")

	o := newTestObserver(rt, reg)
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if r.ServedDigest != "sha256:registry-served" {
		t.Errorf("ServedDigest = %q, want sha256:registry-served", r.ServedDigest)
	}
	want := []string{"sha256:local-running", "sha256:local-running"}
	if len(r.ContainerDigests) != len(want) {
		t.Fatalf("ContainerDigests = %v, want %v", r.ContainerDigests, want)
	}
	for i := range want {
		if r.ContainerDigests[i] != want[i] {
			t.Errorf("ContainerDigests[%d] = %q, want %q", i, r.ContainerDigests[i], want[i])
		}
	}
}

func TestGroupContainers_SkipsExcluded(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	containers := []iwruntime.ContainerObservation{
		container("watched", "ghcr.io/acme/foo:1.2.3", "sha256:a", plat),
		containerLabeled("skipped", "ghcr.io/acme/foo:1.2.3", "sha256:b", plat, map[string]string{skipLabel: "true"}),
		containerLabeled("falseLabel", "ghcr.io/acme/foo:1.2.3", "sha256:c", plat, map[string]string{skipLabel: "false"}),
		containerLabeled("otherLabel", "ghcr.io/acme/bar:2.0.0", "sha256:d", plat, map[string]string{"com.example.other": "x"}),
		containerLabeled("wrongValue", "ghcr.io/acme/baz:3.0.0", "sha256:e", plat, map[string]string{skipLabel: "TRUE"}),
	}

	groups := groupContainers(containers)

	if len(groups) != 3 {
		t.Fatalf("got %d groups, want 3: %v", len(groups), groups)
	}
	for key, members := range groups {
		for _, m := range members {
			if m.Labels[skipLabel] == "true" {
				t.Errorf("group %v contains excluded container %s", key, m.Name)
			}
		}
	}
}

func TestScenario1_StandardSemVer(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", []string{"1.2.4", "1.2.5", "1.3.0", "2.0.0"})
	// Every candidate tag needs a resolvable manifest for the running
	// platform, matching real registry behavior.
	reg.setDigest("acme/foo", "1.2.4", "sha256:v124")
	reg.setDigest("acme/foo", "1.2.5", "sha256:v125")
	reg.setDigest("acme/foo", "1.3.0", "sha256:v130")
	reg.setDigest("acme/foo", "2.0.0", "sha256:v200")

	o := newTestObserver(rt, reg)
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	events := results[0].Events

	if p := findEvent(events, event.PatchAvailable); p == nil || p.CandidateTag != "1.2.5" {
		t.Errorf("expected PATCH_AVAILABLE -> 1.2.5, got %+v", p)
	}
	if m := findEvent(events, event.MajorAvailable); m == nil || m.CandidateTag != "2.0.0" {
		t.Errorf("expected MAJOR_AVAILABLE -> 2.0.0, got %+v", m)
	}
}

func TestScenario3_MutableLatest(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", []string{"1.2.3", "1.2.4"})
	reg.setDigest("acme/foo", "1.2.3", "sha256:AAAA")
	reg.setDigest("acme/foo", "1.2.4", "sha256:BBBB")
	reg.setDigest("acme/foo", "latest", "sha256:AAAA") // starts matching 1.2.3

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:AAAA", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("first Check error: %v", err)
	}
	if e := findEvent(results[0].Events, event.TagChanged); e != nil {
		t.Fatalf("did not expect TAG_CHANGED on baseline check, got %+v", e)
	}

	reg.setDigest("acme/foo", "latest", "sha256:BBBB")
	results, err = o.Check(context.Background())
	if err != nil {
		t.Fatalf("second Check error: %v", err)
	}
	ev := findEvent(results[0].Events, event.TagChanged)
	if ev == nil {
		t.Fatalf("expected TAG_CHANGED on second check")
	}
	if ev.CurrentDigest != "sha256:AAAA" || ev.CandidateDigest != "sha256:BBBB" {
		t.Errorf("digest transition = %s -> %s, want sha256:AAAA -> sha256:BBBB", ev.CurrentDigest, ev.CandidateDigest)
	}
	if ev.CandidateTag != "1.2.4" {
		t.Errorf("expected enrichment to infer candidate tag 1.2.4, got %q", ev.CandidateTag)
	}
}

func TestDigestDrift_OpaqueBackfillFirstRun(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", []string{"1.2.4", "1.2.5"})
	reg.setDigest("acme/foo", "1.2.4", "sha256:new")
	reg.setDigest("acme/foo", "1.2.5", "sha256:other")
	reg.setDigest("acme/foo", "latest", "sha256:new")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:old", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	ev := findEvent(results[0].Events, event.TagChanged)
	if ev == nil {
		t.Fatalf("expected TAG_CHANGED drift on first run behind, events: %+v", results[0].Events)
	}
	if ev.CurrentDigest != "sha256:new" || ev.CandidateDigest != "sha256:new" {
		t.Errorf("drift digests = %s -> %s, want sha256:new -> sha256:new (platform-stable fingerprint)", ev.CurrentDigest, ev.CandidateDigest)
	}
	if ev.CandidateTag != "1.2.4" {
		t.Errorf("expected enrichment to infer 1.2.4, got %q", ev.CandidateTag)
	}
}

func TestDigestDrift_OpaqueEnrichmentUsesPlatformDigest(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", []string{"1.2.4"})
	// Multi-arch image: the tag's index digest differs from its amd64
	// platform manifest. Candidate 1.2.4 serves the same amd64 image.
	reg.setIndexDigest("acme/foo", "latest", "sha256:index-X")
	reg.setDigest("acme/foo", "latest", "sha256:platform-Y")
	reg.setDigest("acme/foo", "1.2.4", "sha256:platform-Y")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:index-Z", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	ev := findEvent(results[0].Events, event.TagChanged)
	if ev == nil {
		t.Fatalf("expected TAG_CHANGED drift, events: %+v", results[0].Events)
	}
	if ev.CandidateDigest != "sha256:platform-Y" {
		t.Errorf("CandidateDigest = %q, want platform digest sha256:platform-Y (stable fingerprint)", ev.CandidateDigest)
	}
	if ev.CandidateTag != "1.2.4" {
		t.Errorf("expected enrichment over the platform digest to infer 1.2.4, got %q", ev.CandidateTag)
	}
}

func TestDigestDrift_OpaqueNoDrift(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "latest", "sha256:same")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:same", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results[0].Events) != 0 {
		t.Errorf("expected no events when running==served, got %+v", results[0].Events)
	}
}

func TestDigestDrift_OpaqueMidWatchNewStaleContainer(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "latest", "sha256:new")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:new", plat),
	}}
	o := newTestObserver(rt, reg)

	if results, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	} else if len(results[0].Events) != 0 {
		t.Fatalf("expected no drift on baseline, got %+v", results[0].Events)
	}

	// A stale container joins the already-watched group mid-watch.
	rt.containers = append(rt.containers, container("foo2", "ghcr.io/acme/foo:latest", "sha256:stale-old", plat))
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("second check error: %v", err)
	}
	ev := findEvent(results[0].Events, event.TagChanged)
	if ev == nil {
		t.Fatalf("expected TAG_CHANGED drift for new stale container, events: %+v", results[0].Events)
	}
	if ev.CurrentDigest != "sha256:new" || ev.CandidateDigest != "sha256:new" {
		t.Errorf("drift digests = %s -> %s, want sha256:new -> sha256:new (platform-stable fingerprint)", ev.CurrentDigest, ev.CandidateDigest)
	}
}

func TestDigestDrift_VersionableFirstRun(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:new")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:old", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	ev := findEvent(results[0].Events, event.TagMutated)
	if ev == nil {
		t.Fatalf("expected TAG_MUTATED drift on first run behind, events: %+v", results[0].Events)
	}
	if ev.CurrentDigest != "sha256:new" || ev.CandidateDigest != "sha256:new" {
		t.Errorf("drift digests = %s -> %s, want sha256:new -> sha256:new (platform-stable fingerprint)", ev.CurrentDigest, ev.CandidateDigest)
	}
}

func TestDigestDrift_TransitionBeatsDrift(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "latest", "sha256:AAAA")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:AAAA", plat),
	}}
	o := newTestObserver(rt, reg)
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	}

	// The registry moves the tag (a real transition) while the container
	// stays behind. Only the transition should surface, not drift.
	reg.setDigest("acme/foo", "latest", "sha256:BBBB")
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("second check error: %v", err)
	}
	events := results[0].Events
	if len(events) != 1 {
		t.Fatalf("want exactly 1 event (the transition), got %d: %+v", len(events), events)
	}
	if events[0].Type != event.TagChanged {
		t.Errorf("expected TAG_CHANGED transition, got %+v", events[0])
	}
}

func TestDigestDrift_UnknownDigestSkipped(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "latest", "sha256:new")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results[0].Events) != 0 {
		t.Errorf("expected no drift events for unknown running digest, got %+v", results[0].Events)
	}
}

func TestDigestDrift_DistinctDigestsEmitSeparateEvents(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "latest", "sha256:new")
	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:old-a", plat),
		container("foo2", "ghcr.io/acme/foo:latest", "sha256:old-b", plat),
		container("foo3", "ghcr.io/acme/foo:latest", "sha256:old-a", plat),
	}}
	results, err := newTestObserver(rt, reg).Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	var drift []event.Event
	for _, e := range results[0].Events {
		if e.Type == event.TagChanged {
			drift = append(drift, e)
		}
	}
	if len(drift) != 2 {
		t.Errorf("want 2 drift events (two distinct old digests), got %d: %+v", len(drift), drift)
	}
}

func TestScenario4_VersionTagMutation(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", []string{"1.2.4"})
	reg.setDigest("acme/foo", "1.2.3", "sha256:AAAA")
	reg.setDigest("acme/foo", "1.2.4", "sha256:CCCC")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:AAAA", plat),
	}}
	o := newTestObserver(rt, reg)

	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	}

	reg.setDigest("acme/foo", "1.2.3", "sha256:BBBB")
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("second check error: %v", err)
	}

	mutated := findEvent(results[0].Events, event.TagMutated)
	if mutated == nil {
		t.Fatalf("expected TAG_MUTATED")
	}
	if mutated.CurrentDigest != "sha256:AAAA" || mutated.CandidateDigest != "sha256:BBBB" {
		t.Errorf("mutation digests = %s -> %s, want sha256:AAAA -> sha256:BBBB", mutated.CurrentDigest, mutated.CandidateDigest)
	}

	patch := findEvent(results[0].Events, event.PatchAvailable)
	if patch == nil || patch.CandidateTag != "1.2.4" {
		t.Errorf("expected PATCH_AVAILABLE -> 1.2.4 to co-occur with TAG_MUTATED, got %+v", patch)
	}
}

func TestScenario7_Deduplication(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	var containers []iwruntime.ContainerObservation
	for i := range 20 {
		containers = append(containers, container(
			fmt.Sprintf("foo%d", i), "ghcr.io/acme/foo:1.2.3", "sha256:current", plat,
		))
	}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", nil)

	rt := &fakeRuntime{containers: containers}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results for 20 containers on the same image, want 1", len(results))
	}
	if len(results[0].ContainerNames) != 20 {
		t.Errorf("got %d container names, want 20", len(results[0].ContainerNames))
	}
	if len(results[0].ContainerPolicies) != 20 {
		t.Errorf("got %d container policies, want 20", len(results[0].ContainerPolicies))
	}
}

func TestScenario9_ContainerRecreation(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", nil)

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("original", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}}
	o := newTestObserver(rt, reg)
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	}

	rt.containers = []iwruntime.ContainerObservation{
		container("recreated", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}
	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("second check error: %v", err)
	}
	if e := findEvent(results[0].Events, event.TagMutated); e != nil {
		t.Errorf("container recreation must not produce TAG_MUTATED, got %+v", e)
	}
}

func TestScenario10_RegistryFailureIsolation(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/good", "1.0.0", "sha256:good")
	reg.setTags("acme/good", nil)
	reg.setResolveError("acme/bad", "1.0.0", errors.New("401 unauthorized"))

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("good1", "ghcr.io/acme/good:1.0.0", "sha256:good", plat),
		container("bad1", "ghcr.io/acme/bad:1.0.0", "sha256:bad", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check should not fail wholesale on one image's registry error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (one failing, one succeeding)", len(results))
	}

	var sawGoodSuccess, sawBadFailure bool
	for _, r := range results {
		if r.Image.Repository == "acme/good" && r.Err == nil {
			sawGoodSuccess = true
		}
		if r.Image.Repository == "acme/bad" && r.Err != nil && r.Stale {
			sawBadFailure = true
		}
	}
	if !sawGoodSuccess {
		t.Errorf("expected acme/good to succeed despite acme/bad failing")
	}
	if !sawBadFailure {
		t.Errorf("expected acme/bad to report a stale, non-nil error result")
	}
}

func TestScenario6_OtherPlatform(t *testing.T) {
	amd64 := image.Platform{OS: "linux", Architecture: "amd64"}
	arm64 := image.Platform{OS: "linux", Architecture: "arm64"}

	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", []string{"1.2.4"})
	// 1.2.4 has a manifest, but only for arm64 -- not the amd64 platform
	// the container is actually running.
	reg.setPlatforms("acme/foo", "1.2.4", []image.Platform{arm64})
	reg.setDigest("acme/foo", "1.2.4", "sha256:v124-arm64")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:current", amd64),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	events := results[0].Events

	if p := findEvent(events, event.PatchAvailable); p != nil {
		t.Errorf("expected NO actionable PATCH_AVAILABLE for an arm64-only candidate on an amd64 host, got %+v", p)
	}
	other := findEvent(events, event.OtherPlatformUpdate)
	if other == nil {
		t.Fatalf("expected OTHER_PLATFORM_UPDATE to be detected")
	}
	if other.CandidateTag != "1.2.4" {
		t.Errorf("OTHER_PLATFORM_UPDATE CandidateTag = %q, want 1.2.4", other.CandidateTag)
	}

	if results[0].EffectivePolicy.Allows(event.OtherPlatformUpdate) {
		t.Errorf("expected OtherPlatform to be disabled by default policy")
	}
}

type fakeEnrichmentObserver struct {
	calls []bool // each entry is the success value passed to ObserveEnrichment
}

func (f *fakeEnrichmentObserver) ObserveEnrichment(success bool) {
	f.calls = append(f.calls, success)
}

func TestEnrichmentObserver_RecordsSuccessAndFailure(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", []string{"1.2.3", "1.2.4"})
	reg.setDigest("acme/foo", "1.2.3", "sha256:AAAA")
	reg.setDigest("acme/foo", "1.2.4", "sha256:BBBB")
	reg.setDigest("acme/foo", "latest", "sha256:AAAA")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:AAAA", plat),
	}}
	o := newTestObserver(rt, reg)
	obs := &fakeEnrichmentObserver{}
	o.Metrics = obs

	// Baseline check: no digest change yet, so enrichment shouldn't run
	// at all.
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	}
	if len(obs.calls) != 0 {
		t.Fatalf("expected no enrichment calls before any digest change, got %d", len(obs.calls))
	}

	// latest moves to a digest matching 1.2.4 -> enrichment should
	// succeed and be recorded.
	reg.setDigest("acme/foo", "latest", "sha256:BBBB")
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("second check error: %v", err)
	}
	if len(obs.calls) != 1 || !obs.calls[0] {
		t.Errorf("expected exactly one successful enrichment call, got %v", obs.calls)
	}

	// latest moves again, this time to a digest with no matching tag ->
	// enrichment should be attempted but recorded as unsuccessful.
	reg.setDigest("acme/foo", "latest", "sha256:CCCC")
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("third check error: %v", err)
	}
	if len(obs.calls) != 2 || obs.calls[1] {
		t.Errorf("expected a second, unsuccessful enrichment call, got %v", obs.calls)
	}
}

func TestEnrichmentObserver_NilIsSafe(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setTags("acme/foo", nil)
	reg.setDigest("acme/foo", "latest", "sha256:AAAA")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:latest", "sha256:AAAA", plat),
	}}
	o := newTestObserver(rt, reg)
	// o.Metrics is nil by default -- must not panic even when enrichment
	// actually runs.
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("baseline check error: %v", err)
	}
	reg.setDigest("acme/foo", "latest", "sha256:BBBB")
	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("second check error: %v", err)
	}
}

func TestPartial_CandidateResolveErrorIsFlagged(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", []string{"1.2.4"})
	// 1.2.4 exists in the tag list, but resolving it transiently fails
	// (e.g. a 500 or timeout) - distinct from it simply not existing.
	reg.setResolveError("acme/foo", "1.2.4", errors.New("transient registry error"))

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}

	if findEvent(results[0].Events, event.PatchAvailable) != nil {
		t.Errorf("expected no PATCH_AVAILABLE event when the candidate couldn't be resolved (can't confirm platform availability)")
	}
	if results[0].Err != nil {
		t.Errorf("expected Err to remain nil (the CURRENT tag's own resolve succeeded) -- got %v", results[0].Err)
	}
	if !results[0].Partial {
		t.Errorf("expected Partial=true: a candidate resolve failed even though the overall check looked successful")
	}
}

func TestPartial_ListTagsErrorIsFlagged(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.listErr = errors.New("registry unavailable for tag listing")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if results[0].Err != nil {
		t.Errorf("expected Err to remain nil, got %v", results[0].Err)
	}
	if !results[0].Partial {
		t.Errorf("expected Partial=true when ListTags fails")
	}
}

func TestPartial_CleanCheckIsNotPartial(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3", "sha256:current")
	reg.setTags("acme/foo", nil)

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3", "sha256:current", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if results[0].Partial {
		t.Errorf("expected Partial=false for a fully successful check")
	}
}

func TestCandidateResolve_DedupedWithinOneCycle(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "1.2.3-alpine3.22", "sha256:current")
	// 1.2.4-alpine3.23 is simultaneously the ApplicationPatch winner AND
	// (since it's the only tag with the newest of both components) the
	// combined candidate
	reg.setTags("acme/foo", []string{"1.2.4-alpine3.23"})
	reg.setDigest("acme/foo", "1.2.4-alpine3.23", "sha256:v124")

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("foo1", "ghcr.io/acme/foo:1.2.3-alpine3.22", "sha256:current", plat),
	}}
	o := newTestObserver(rt, reg)

	if _, err := o.Check(context.Background()); err != nil {
		t.Fatalf("Check error: %v", err)
	}

	// Both ApplicationPatch and BaseAdvancement point at the same tag
	// here (1.2.4-alpine3.23 is simultaneously the newest app version
	// and newest base version among the one available candidate), so
	// without memoization this would resolve twice.
	calls := reg.resolveCallsCount("acme/foo", "1.2.4-alpine3.23")
	if calls != 1 {
		t.Errorf("expected exactly 1 resolve call for a candidate tag referenced by multiple categories, got %d", calls)
	}
}

func TestDigestPinned_InferredVersionAndCandidates(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "sha256:pinned", "sha256:pinned")
	reg.setDigest("acme/foo", "1.2.3", "sha256:pinned")
	reg.setDigest("acme/foo", "1.2.4", "sha256:v124")
	reg.setTags("acme/foo", []string{"1.2.3", "1.2.4"})

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("pinned1", "ghcr.io/acme/foo@sha256:pinned", "sha256:pinned", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	r := results[0]
	if !r.Image.IsDigestPinned() {
		t.Fatalf("expected digest-pinned image reference, got %s", r.Image.String())
	}
	if len(r.Events) != 1 {
		t.Fatalf("expected 1 event, got %d: %+v", len(r.Events), r.Events)
	}
	ev := r.Events[0]
	if ev.Type != event.PatchAvailable || ev.CurrentTag != "1.2.3" || ev.CandidateTag != "1.2.4" {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestDigestPinned_NoMatchingTag(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	reg.setDigest("acme/foo", "sha256:orphan", "sha256:orphan")
	reg.setDigest("acme/foo", "1.2.3", "sha256:other")
	reg.setTags("acme/foo", []string{"1.2.3"})

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("pinned1", "ghcr.io/acme/foo@sha256:orphan", "sha256:orphan", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if len(results[0].Events) != 0 {
		t.Errorf("expected no events for unmatched digest-pinned image, got %+v", results[0].Events)
	}
}

func TestDigestPinned_IndexDigestMatch(t *testing.T) {
	plat := image.Platform{OS: "linux", Architecture: "amd64"}
	reg := newFakeRegistry()
	// Pinned to a multi-arch index digest that differs from the platform manifest digest.
	reg.setDigest("acme/foo", "sha256:index123", "sha256:amd64-123")
	reg.setIndexDigest("acme/foo", "sha256:index123", "sha256:index123")
	reg.setDigest("acme/foo", "1.2.3", "sha256:amd64-other")
	reg.setIndexDigest("acme/foo", "1.2.3", "sha256:index123")
	reg.setDigest("acme/foo", "1.2.4", "sha256:amd64-124")
	reg.setTags("acme/foo", []string{"1.2.3", "1.2.4"})

	rt := &fakeRuntime{containers: []iwruntime.ContainerObservation{
		container("pinned1", "ghcr.io/acme/foo@sha256:index123", "sha256:index123", plat),
	}}
	o := newTestObserver(rt, reg)

	results, err := o.Check(context.Background())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(results) != 1 || len(results[0].Events) != 1 {
		t.Fatalf("expected 1 result with 1 event, got %+v", results)
	}
	ev := results[0].Events[0]
	if ev.Type != event.PatchAvailable || ev.CurrentTag != "1.2.3" || ev.CandidateTag != "1.2.4" {
		t.Errorf("unexpected event: %+v", ev)
	}
}
