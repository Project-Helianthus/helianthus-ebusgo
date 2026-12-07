package engine

import (
	"expvar"
	"testing"
)

func TestMetricVars(t *testing.T) {
	groups := []struct {
		kind    string
		names   []string
		publish func(string) expvar.Var
		lookup  func(string) expvar.Var
		zero    string
	}{
		{
			kind: "map",
			names: []string{
				"observe_first_dedup_pending_flush_total",
				"observe_first_dedup_adjudications_total",
				"observe_first_dedup_degraded_transitions_total",
			},
			publish: func(name string) expvar.Var {
				metric := expvar.NewMap(name)
				metric.Add("sample", 7)
				return metric
			},
			lookup: func(name string) expvar.Var { return expvarMap(name) },
			zero:   "{}",
		},
		{
			kind: "int",
			names: []string{
				"observe_first_dedup_epoch",
				"observe_first_dedup_epoch_reset_total",
				"observe_first_dedup_local_participant_inbound_total",
			},
			publish: func(name string) expvar.Var {
				metric := expvar.NewInt(name)
				metric.Set(7)
				return metric
			},
			lookup: func(name string) expvar.Var { return expvarInt(name) },
			zero:   "0",
		},
		{
			kind:  "string",
			names: []string{"observe_first_dedup_state"},
			publish: func(name string) expvar.Var {
				metric := expvar.NewString(name)
				metric.Set("sample")
				return metric
			},
			lookup: func(name string) expvar.Var { return expvarString(name) },
			zero:   `""`,
		},
	}
	for _, group := range groups {
		for _, name := range group.names {
			t.Run(name, func(t *testing.T) {
				published := expvar.Get(name)
				// With only metric_vars.go linked, the test publishes the host's variable.
				if published == nil {
					published = group.publish(name)
				}
				before := published.String()
				got := group.lookup(name)
				if got != published {
					t.Fatalf("lookup returned %p, want published variable %p", got, published)
				}
				if got.String() != before {
					t.Fatalf("lookup changed metric value to %s, want %s", got, before)
				}
			})
		}
		t.Run("create_"+group.kind, func(t *testing.T) {
			name := t.Name()
			for expvar.Get(name) != nil {
				name += "_"
			}
			got := group.lookup(name)
			if expvar.Get(name) != got {
				t.Fatalf("lookup did not publish %q", name)
			}
			if got.String() != group.zero {
				t.Fatalf("new metric value is %s, want %s", got, group.zero)
			}
		})
	}
}
