package engine

import "expvar"

func expvarMap(name string) *expvar.Map {
	if metric, ok := expvar.Get(name).(*expvar.Map); ok {
		return metric
	}
	return expvar.NewMap(name)
}

func expvarInt(name string) *expvar.Int {
	if metric, ok := expvar.Get(name).(*expvar.Int); ok {
		return metric
	}
	return expvar.NewInt(name)
}

func expvarString(name string) *expvar.String {
	if metric, ok := expvar.Get(name).(*expvar.String); ok {
		return metric
	}
	return expvar.NewString(name)
}
