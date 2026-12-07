package adaptermux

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
				"adaptermux_gateway_escape_echo_failures_total",
				"adaptermux_session_frame_latency_us_bucket_total",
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
			kind:  "int",
			names: []string{"adaptermux_session_backlog_flushes_total"},
			publish: func(name string) expvar.Var {
				metric := expvar.NewInt(name)
				metric.Set(7)
				return metric
			},
			lookup: func(name string) expvar.Var { return expvarInt(name) },
			zero:   "0",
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
