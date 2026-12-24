package search

import (
	"testing"
	"time"
)

func TestDurationBeforePartialDate(t *testing.T) {
	location, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	parser := parser{opts: Options{Now: time.Date(2026, 12, 24, 12, 0, 0, 0, location)}}
	tests := []struct {
		interval string
		min      time.Time
		max      time.Time
	}{
		{"P1M/2014-05", time.Date(2014, 4, 1, 0, 0, 1, 0, location), time.Date(2014, 5, 1, 0, 0, 0, 0, location)},
		{"P1Y/2015", time.Date(2014, 1, 1, 0, 0, 1, 0, location), time.Date(2015, 1, 1, 0, 0, 0, 0, location)},
		{"P1M/2014-05-15T12:00:00", time.Date(2014, 4, 15, 12, 0, 1, 0, location), time.Date(2014, 5, 15, 12, 0, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.interval, func(t *testing.T) {
			span := parser.interval(tt.interval)
			if got := time.Unix(span.min, 0).In(location); got != tt.min {
				t.Errorf("lower bound = %s, want %s", got, tt.min)
			}
			if got := time.Unix(span.max, 0).In(location); got != tt.max {
				t.Errorf("upper bound = %s, want %s", got, tt.max)
			}
		})
	}
}
