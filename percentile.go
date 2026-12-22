package sqlite

import (
	"fmt"
	"math"
	"sort"
)

// The percentile family mirrors ext/misc/percentile.c, which the C shell build
// carries: median(Y) is percentile(Y,50), percentile takes a fraction from 0 to
// 100 and percentile_cont/percentile_disc a fraction from 0 to 1. The fraction
// must agree across the group and every non-NULL value must be numeric.

// percentileAcc collects the values of one group or window frame.
type percentileAcc struct {
	name    string
	frac    float64
	fracSet bool
	vals    []float64
}

func newPercentileAcc(name string) *percentileAcc {
	return &percentileAcc{name: name}
}

func percentileMaxFraction(name string) float64 {
	if name == "percentile" {
		return 100
	}
	return 1
}

// step adds one row. hasFrac reports whether the aggregate was called with a
// fraction argument, which only median omits.
func (p *percentileAcc) step(y Value, frac Value, hasFrac bool) error {
	if hasFrac != (p.name != "median") {
		if p.name == "median" {
			return fmt.Errorf("wrong number of arguments to function median()")
		}
		return fmt.Errorf("wrong number of arguments to function %s()", p.name)
	}
	want := 0.5
	if hasFrac {
		max := percentileMaxFraction(p.name)
		n := applyAffinityValue(frac, affNumeric)
		if n.Kind != KindInt && n.Kind != KindFloat {
			return fmt.Errorf("the fraction argument to %s() is not between 0.0 and %.1f", p.name, max)
		}
		f, err := valueFloat(n)
		if err != nil {
			return fmt.Errorf("the fraction argument to %s() is not between 0.0 and %.1f", p.name, max)
		}
		want = f / max
		if !(want >= 0 && want <= 1) {
			return fmt.Errorf("the fraction argument to %s() is not between 0.0 and %.1f", p.name, max)
		}
	}
	if !p.fracSet {
		p.frac = want
		p.fracSet = true
	} else if diff := p.frac - want; diff < -0.001 || diff > 0.001 {
		return fmt.Errorf("the fraction argument to %s() is not the same for all input rows", p.name)
	}
	if y.Kind == KindNull {
		return nil
	}
	if y.Kind != KindInt && y.Kind != KindFloat {
		return fmt.Errorf("input to %s() is not numeric", p.name)
	}
	f := float64(y.Int)
	if y.Kind == KindFloat {
		f = y.Float
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return fmt.Errorf("Inf input to %s()", p.name)
	}
	p.vals = append(p.vals, f)
	return nil
}

// value returns the interpolated (or, for percentile_disc, the nearest lower)
// value, always as a real.
func (p *percentileAcc) value() Value {
	if len(p.vals) == 0 {
		return Null()
	}
	sort.Float64s(p.vals)
	ix := p.frac * float64(len(p.vals)-1)
	i1 := int(ix)
	if p.name == "percentile_disc" {
		return Float(p.vals[i1])
	}
	i2 := i1
	if ix != float64(i1) && i1 != len(p.vals)-1 {
		i2 = i1 + 1
	}
	v1 := p.vals[i1]
	v2 := p.vals[i2]
	return Float(v1 + (v2-v1)*(ix-float64(i1)))
}

func isPercentileName(name string) bool {
	switch name {
	case "median", "percentile", "percentile_cont", "percentile_disc":
		return true
	}
	return false
}
