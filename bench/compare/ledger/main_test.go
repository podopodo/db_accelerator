package main

import (
	"strings"
	"testing"
)

// The check must notice every way in which a transaction can go wrong.
// tags: benchmark_transactions
func TestJudgeNoticesBrokenTransactions(t *testing.T) {
	transfer := func(id int64) entry { return entry{id: id, source: 0, target: 1, amount: 10} }
	for name, test := range map[string]struct {
		entries  []entry
		balances []int64
		want     string // empty when nothing is wrong
	}{
		"correct":                      {[]entry{transfer(1), transfer(2)}, []int64{start - 20, start + 20}, ""},
		"unknown and not saved":        {[]entry{transfer(1)}, []int64{start - 10, start + 10}, ""},
		"confirmed but lost":           {[]entry{transfer(2)}, []int64{start - 10, start + 10}, "1 of 1 confirmed transfers are missing"},
		"told failed but saved":        {[]entry{transfer(1), transfer(3)}, []int64{start - 20, start + 20}, "told: failed"},
		"rolled back but saved":        {[]entry{transfer(1), transfer(4)}, []int64{start - 20, start + 20}, "told: rolled back"},
		"only the first half applied":  {[]entry{transfer(1)}, []int64{start - 10, start}, "account 1 has 10000"},
		"lost update":                  {[]entry{transfer(1), transfer(2)}, []int64{start - 10, start + 20}, "account 0 has 9990"},
		"applied twice":                {[]entry{transfer(1)}, []int64{start - 20, start + 20}, "account 0 has 9980"},
		"money moved without an entry": {[]entry{transfer(1)}, []int64{start - 15, start + 15}, "account 0 has 9985"},
	} {
		b := &book{told: map[int64]string{1: "confirmed", 2: "unknown", 3: "failed", 4: "rolled back"}, counts: report{Confirmed: 1, Unknown: 1}}
		b.judge(test.entries, test.balances)
		found := strings.Join(b.counts.Wrong, "; ")
		if test.want == "" && found != "" || !strings.Contains(found, test.want) {
			t.Errorf("%s: found %q, want %q", name, found, test.want)
		}
	}
}
