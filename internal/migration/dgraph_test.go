package migration

import "testing"

func TestPlanDGraph(t *testing.T) {
	tests := []struct {
		name     string
		recorded string
		shipped  string
		same     bool
		want     dgraphPlan
		wantErr  bool
	}{
		{name: "no recorded version and schema differs: apply and record", recorded: "", shipped: "v25", same: false,
			want: dgraphPlan{apply: true, record: true}},
		{name: "no recorded version and schema identical: record only", recorded: "", shipped: "v25", same: true,
			want: dgraphPlan{record: true}},
		{name: "recorded older than shipped: apply and record", recorded: "v24", shipped: "v25", same: false,
			want: dgraphPlan{apply: true, record: true}},
		{name: "recorded equals shipped and schema identical: nothing", recorded: "v25", shipped: "v25", same: true,
			want: dgraphPlan{}},
		{name: "recorded equals shipped and schema differs: apply, flagged as unbumped", recorded: "v25", shipped: "v25", same: false,
			want: dgraphPlan{apply: true, unbumped: true}},
		{name: "recorded newer than shipped: leave DGraph", recorded: "v26", shipped: "v25", same: false,
			want: dgraphPlan{newer: true}},
		{name: "versions compare as numbers, not strings: v10 is newer than v9", recorded: "v10", shipped: "v9", same: false,
			want: dgraphPlan{newer: true}},
		{name: "unparseable shipped version: error", recorded: "v25", shipped: "25", wantErr: true},
		{name: "unparseable recorded version: error", recorded: "latest", shipped: "v25", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := planDGraph(tt.recorded, tt.shipped, tt.same)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want an error, got plan %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
