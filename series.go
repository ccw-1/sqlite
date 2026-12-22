package sqlite

import "fmt"

const maxSeriesRows = 1000000

func generateSeriesRelation(args []qexpr) ([]string, [][]Value, error) {
	if len(args) > 3 {
		return nil, nil, fmt.Errorf("%w: generate_series arity", ErrSyntax)
	}
	vals := make([]Value, len(args))
	for i, a := range args {
		v, err := a.eval(0, nil)
		if err != nil {
			return nil, nil, err
		}
		if v.Kind == KindNull {
			return []string{"value"}, nil, nil
		}
		vals[i] = v
	}
	var start int64
	var stop int64 = 4294967295
	var step int64 = 1
	if len(vals) >= 1 {
		start = int64(valueFloatOrZero(vals[0]))
	}
	if len(vals) >= 2 {
		stop = int64(valueFloatOrZero(vals[1]))
	}
	if len(vals) == 3 {
		step = int64(valueFloatOrZero(vals[2]))
		if step == 0 {
			step = 1
		}
	}
	if step > 0 && start > stop || step < 0 && start < stop {
		return []string{"value"}, nil, nil
	}
	count := int64(0)
	if step > 0 {
		count = (stop-start)/step + 1
	} else {
		count = (start-stop)/(-step) + 1
	}
	if count > maxSeriesRows {
		return nil, nil, fmt.Errorf("%w: generate_series more than %d rows", ErrUnsupported, maxSeriesRows)
	}
	rows := make([][]Value, 0, count)
	v := start
	for i := int64(0); i < count; i++ {
		rows = append(rows, []Value{Int(v), Int(i + 1)})
		v += step
	}
	return []string{"value"}, rows, nil
}
