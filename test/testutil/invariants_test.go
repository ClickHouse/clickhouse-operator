package testutil

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"

	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

func TestRollingOrderViolation(t *testing.T) {
	const settled, superseded, target = "settled", "superseded", "target"

	type pass struct {
		target    string
		revisions []string
		updating  []bool
	}

	for _, test := range []struct {
		name      string
		settled   string
		passes    []pass
		violation bool
	}{
		{
			name:    "target goes first to the in-flight replica of a superseded rollout",
			settled: settled,
			passes:  []pass{{target: target, revisions: []string{settled, target, superseded}}},
		},
		{
			name:    "highest replica follows the retargeted in-flight replica",
			settled: settled,
			passes:  []pass{{target: target, revisions: []string{target, superseded, target}}},
		},
		{
			name:    "last replica is retargeted before its StatefulSet finishes rolling",
			settled: settled,
			passes: []pass{
				{
					target:    superseded,
					revisions: []string{superseded, superseded, superseded},
					updating:  []bool{true, false, false},
				},
				{target: target, revisions: []string{target, superseded, superseded}},
			},
		},
		{
			name:    "last replica is retargeted after its StatefulSet finished rolling",
			settled: settled,
			passes: []pass{
				{target: superseded, revisions: []string{superseded, superseded, superseded}},
				{target: target, revisions: []string{target, superseded, superseded}},
			},
			violation: true,
		},
		{
			name:      "rollout starts below the highest replica",
			settled:   settled,
			passes:    []pass{{target: target, revisions: []string{settled, target, settled}}},
			violation: true,
		},
		{
			name:      "rollout skips a replica",
			settled:   settled,
			passes:    []pass{{target: target, revisions: []string{target, settled, target}}},
			violation: true,
		},
		{
			name:      "order is strict without a settled revision",
			passes:    []pass{{target: target, revisions: []string{target, superseded, target}}},
			violation: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			group := &stsGroup{settledRevision: test.settled, everReady: map[int]bool{}}

			var message string

			for _, pass := range test.passes {
				ready := map[int]bool{}
				items := make([]indexedReplica, 0, len(pass.revisions))

				for index, revision := range pass.revisions {
					sts := &appsv1.StatefulSet{}
					controllerutil.AddSpecHashToObject(sts, revision)

					if index < len(pass.updating) && pass.updating[index] {
						sts.Generation = sts.Status.ObservedGeneration + 1
					}

					items = append(items, indexedReplica{sts: sts, index: index})
					ready[index] = true
				}

				group.lastReady = ready
				message = group.rollingOrderViolation(items, ready, pass.target, len(items))
			}

			if (message != "") != test.violation {
				t.Fatalf("rollingOrderViolation() = %q, want violation: %t", message, test.violation)
			}
		})
	}
}
