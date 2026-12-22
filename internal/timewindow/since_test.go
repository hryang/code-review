package timewindow

import (
	"testing"
	"time"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		raw     string
		want    time.Time
		wantOK  bool
		wantErr bool
	}{
		{name: "empty", raw: "   ", wantOK: false},
		{
			name:   "rfc3339nano",
			raw:    "2026-12-20T10:15:30.123456789Z",
			want:   time.Date(2026, 12, 20, 10, 15, 30, 123456789, time.UTC),
			wantOK: true,
		},
		{
			name:   "rfc3339",
			raw:    "2026-12-20T10:15:30Z",
			want:   time.Date(2026, 12, 20, 10, 15, 30, 0, time.UTC),
			wantOK: true,
		},
		{
			name:   "date only",
			raw:    "2026-12-18",
			want:   time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
			wantOK: true,
		},
		{
			name:   "hours duration",
			raw:    "24h",
			want:   now.Add(-24 * time.Hour),
			wantOK: true,
		},
		{
			name:   "minutes duration",
			raw:    "30m",
			want:   now.Add(-30 * time.Minute),
			wantOK: true,
		},
		{
			name:   "integer days",
			raw:    "7d",
			want:   now.Add(-7 * 24 * time.Hour),
			wantOK: true,
		},
		{
			name:   "fractional days",
			raw:    "1.5d",
			want:   now.Add(-36 * time.Hour),
			wantOK: true,
		},
		{name: "negative duration", raw: "-2h", wantErr: true},
		{name: "negative days", raw: "-3d", wantErr: true},
		{name: "nan days", raw: "NaNd", wantErr: true},
		{name: "inf days", raw: "Infd", wantErr: true},
		{name: "invalid string", raw: "bogus", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ParseSince(tc.raw, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseSince(%q) expected error, got nil", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSince(%q) unexpected error: %v", tc.raw, err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ParseSince(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("ParseSince(%q) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}
