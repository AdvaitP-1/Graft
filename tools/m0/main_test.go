package main

import "testing"

func validReport() report {
	root := datasetStat{Name: "graft"}
	r := report{Initial: []datasetStat{root}, Final: []datasetStat{root}}
	for _, name := range []string{"cold-seed", "warm-seed", "warm-restore", "cold-clone", "warm-clone"} {
		stat := datasetStat{Name: "graft/" + name, Origin: "-", Used: 10, Referenced: 100}
		if name == "cold-clone" || name == "warm-clone" {
			stat.Origin = "graft/cold-seed@golden"
		}
		r.Trials = append(r.Trials, trial{Name: name, BeforeBoot: stat, AfterLoad: stat})
	}
	r.AfterMigration = datasetStat{Name: "graft/warm-clone", Used: 50}
	return r
}

func TestReportRequiresEvidence(t *testing.T) {
	if err := validReport().validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*report){
		"orphan":           func(r *report) { r.Final = append(r.Final, r.AfterMigration) },
		"wrong pool":       func(r *report) { r.Final[0].Name = "other" },
		"missing baseline": func(r *report) { r.Trials = r.Trials[1:] },
		"remapped PVC":     func(r *report) { r.Trials[3].BeforeBoot.Name = "other" },
		"shared writable dataset": func(r *report) {
			r.Trials[3].BeforeBoot = r.Trials[4].BeforeBoot
			r.Trials[3].AfterLoad = r.Trials[4].AfterLoad
		},
		"different origins":  func(r *report) { r.Trials[3].AfterLoad.Origin = "graft/cold-seed@other" },
		"missing origin":     func(r *report) { r.Trials[3].AfterLoad.Origin = "-"; r.Trials[4].AfterLoad.Origin = "-" },
		"wrong writer":       func(r *report) { r.AfterMigration.Name = "graft/cold-clone" },
		"no detected writes": func(r *report) { r.AfterMigration.Used = r.Trials[4].AfterLoad.Used },
	}
	for name, modify := range cases {
		t.Run(name, func(t *testing.T) {
			r := validReport()
			modify(&r)
			if err := r.validate(); err == nil {
				t.Fatal("accepted invalid benchmark evidence")
			}
		})
	}
}
