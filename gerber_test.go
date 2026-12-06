package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func writeTempGerber(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.gbr")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed writing temp gerber: %v", err)
	}
	return path
}

func TestEvaluateMacroExpression(t *testing.T) {
	params := []float64{2.0, 3.0, 4.0}
	cases := []struct {
		expr string
		want float64
	}{
		{"$1", 2.0},
		{"$1+$2", 5.0},
		{"$3-$1", 2.0},
		{"-$1", -2.0},
		{"$1+$2x$3", 14.0},
		{"($1+$2)x$3", 20.0},
		{"$3/$1", 2.0},
		{"10-3-2", 5.0},
		{"$1+-0.5", 1.5},
		{"0.25X4", 1.0},
	}

	for _, tc := range cases {
		got := evaluateMacroExpression(tc.expr, params)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("evaluateMacroExpression(%q) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func TestParseGerber_InchNormalization(t *testing.T) {
	// 1 inch x 1 inch square flash at (0,0) and (1,1)
	gbr := `%FSLAX24Y24*%
%MOIN*%
%ADD10C,0.1*%
D10*
X00000Y00000D03*
X10000Y10000D03*
M02*
`
	gf, err := ParseGerber(writeTempGerber(t, gbr))
	if err != nil {
		t.Fatalf("ParseGerber failed: %v", err)
	}
	if gf.State.Units != "IN" {
		t.Fatalf("expected units IN, got %q", gf.State.Units)
	}

	b := gf.CalculateBounds()
	// 0..25.4 mm plus 2mm padding on each side -> [-2, 27.4]
	if math.Abs(b.MinX-(-2.0)) > 1e-6 || math.Abs(b.MaxX-27.4) > 1e-6 {
		t.Errorf("unexpected bounds in mm: %+v", b)
	}

	img := gf.Render(100, &b)
	// Width = 29.4 mm * (100 / 25.4) ~= 116 px
	if img.Bounds().Dx() < 110 || img.Bounds().Dx() > 125 {
		t.Errorf("unexpected rendered width: %d", img.Bounds().Dx())
	}
}

func TestParseGerber_ModalDrawAndRegionFill(t *testing.T) {
	gbr := `%FSLAX24Y24*%
%MOMM*%
G36*
X00000Y00000D02*
X40000Y00000D01*
X40000Y40000*
X00000Y40000*
X00000Y00000*
G37*
M02*
`
	gf, err := ParseGerber(writeTempGerber(t, gbr))
	if err != nil {
		t.Fatalf("ParseGerber failed: %v", err)
	}

	b := Bounds{MinX: -1, MinY: -1, MaxX: 5, MaxY: 5}
	img := gf.Render(254, &b) // 10 px/mm -> 60x60 image

	// Center of the 4x4mm region is at (2, 2) -> px (30, 30)
	center := img.GrayAt(30, 30).Y
	if center != 255 {
		t.Errorf("expected region interior to be filled (255), got %d", center)
	}
	// Outside region at (0, 0) pixel
	outside := img.GrayAt(1, 1).Y
	if outside != 0 {
		t.Errorf("expected region exterior to be black (0), got %d", outside)
	}
}

func TestParseGerber_MacroOutlinePrimitiveWithRotationAndVars(t *testing.T) {
	// RS-274X Primitive 4: N=4 vertices after start point (5 pairs total) + rotation at end.
	// Also tests macro variable assignment ($3=$1/2).
	gbr := `%FSLAX24Y24*%
%MOMM*%
%AMBoxMacro*
$3=$1/2*
$4=$2/2*
4,1,4,-$3,-$4,$3,-$4,$3,$4,-$3,$4,-$3,-$4,90*%
%ADD10BoxMacro,4.0X2.0*%
D10*
X50000Y50000D03*
M02*
`
	gf, err := ParseGerber(writeTempGerber(t, gbr))
	if err != nil {
		t.Fatalf("ParseGerber failed: %v", err)
	}

	b := Bounds{MinX: 0, MinY: 0, MaxX: 10, MaxY: 10}
	img := gf.Render(254, &b) // 10 px/mm -> 100x100 image, flash at (50, 50)

	// Before rotation: 4mm wide (X: 3..7), 2mm tall (Y: 4..6).
	// Rotated 90 deg CCW: 2mm wide (X: 4..6 -> px 40..60), 4mm tall (Y: 3..7 -> px 30..70).
	if img.GrayAt(50, 35).Y != 255 {
		t.Errorf("expected rotated box to cover (50, 35)")
	}
	if img.GrayAt(35, 50).Y != 0 {
		t.Errorf("expected rotated box NOT to cover (35, 50)")
	}
}
