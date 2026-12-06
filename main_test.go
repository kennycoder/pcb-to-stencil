package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateConfig(t *testing.T) {
	valid := Config{
		StencilHeight: DefaultStencilHeight,
		WallHeight:    DefaultWallHeight,
		WallThickness: DefaultWallThickness,
		DPI:           DefaultDPI,
	}
	if err := ValidateConfig(valid); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}

	badCases := []Config{
		{StencilHeight: -1, WallHeight: 2, WallThickness: 1, DPI: 500},
		{StencilHeight: 0.16, WallHeight: 2, WallThickness: 1, DPI: 100000},
		{StencilHeight: math.NaN(), WallHeight: 2, WallThickness: 1, DPI: 500},
		{StencilHeight: 0.16, WallHeight: 0, WallThickness: 1, DPI: 500},
	}
	for i, cfg := range badCases {
		if err := ValidateConfig(cfg); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, cfg)
		}
	}
}

func TestComputeWallMask(t *testing.T) {
	// 100x100 image with a white rectangular outline from (25,25) to (75,75)
	// with a 2px gap in the top edge to verify gap closing.
	img := image.NewGray(image.Rect(0, 0, 100, 100))
	for x := 25; x <= 75; x++ {
		if x < 49 || x > 50 { // 2px gap
			img.Pix[25*img.Stride+x] = 255
		}
		img.Pix[75*img.Stride+x] = 255
	}
	for y := 25; y <= 75; y++ {
		img.Pix[y*img.Stride+25] = 255
		img.Pix[y*img.Stride+75] = 255
	}

	pixelToMM := 0.1 // 10 px/mm -> gapClosingPixels=5, thickness=1mm -> 10px
	wallMask, boardMask := ComputeWallMask(img, 1.0, pixelToMM)

	if !boardMask[50*100+50] {
		t.Errorf("expected center (50,50) to be inside board")
	}
	if boardMask[5*100+5] || wallMask[5*100+5] {
		t.Errorf("expected corner (5,5) to be outside board and wall")
	}
	if !wallMask[20*100+50] {
		t.Errorf("expected (50,20) just outside outline to be wall")
	}
	if wallMask[50*100+50] {
		t.Errorf("expected center (50,50) NOT to be wall")
	}
}

func TestGenerateMeshAndWriteSTL(t *testing.T) {
	// 10x10 completely solid stencil -> greedy 2D merge should produce exactly 1 box (12 triangles)
	img := image.NewGray(image.Rect(0, 0, 10, 10))
	cfg := Config{
		StencilHeight: 0.2,
		WallHeight:    2.0,
		WallThickness: 1.0,
		DPI:           254, // 10 px/mm
	}

	tris := GenerateMeshFromImages(img, nil, cfg)
	if len(tris) != 12 {
		t.Fatalf("expected 12 triangles for single solid rectangle, got %d", len(tris))
	}

	stlPath := filepath.Join(t.TempDir(), "out.stl")
	if err := WriteSTL(stlPath, tris); err != nil {
		t.Fatalf("WriteSTL failed: %v", err)
	}

	data, err := os.ReadFile(stlPath)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	expectedSize := 80 + 4 + 12*50
	if len(data) != expectedSize {
		t.Fatalf("STL size = %d, want %d", len(data), expectedSize)
	}

	count := binary.LittleEndian.Uint32(data[80:84])
	if count != 12 {
		t.Fatalf("STL triangle count = %d, want 12", count)
	}

	// Verify first triangle has a unit-length normal (not 0,0,0)
	nx := math.Float32frombits(binary.LittleEndian.Uint32(data[84:88]))
	ny := math.Float32frombits(binary.LittleEndian.Uint32(data[88:92]))
	nz := math.Float32frombits(binary.LittleEndian.Uint32(data[92:96]))
	normLen := math.Sqrt(float64(nx*nx + ny*ny + nz*nz))
	if math.Abs(normLen-1.0) > 1e-5 {
		t.Errorf("expected unit normal, got (%v, %v, %v) len=%v", nx, ny, nz, normLen)
	}
}

func TestHandlers(t *testing.T) {
	// 1. Index handler
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	indexHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("indexHandler status = %d, want 200", rec.Code)
	}

	// 2. Download path traversal rejection
	for _, badPath := range []string{"/download/../main.go", "/download/foo.gbr", "/download/a/b.stl"} {
		req := httptest.NewRequest(http.MethodGet, badPath, nil)
		rec := httptest.NewRecorder()
		downloadHandler(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("downloadHandler(%q) status = %d, want 400", badPath, rec.Code)
		}
	}

	// 3. Upload handler rejects out-of-range DPI
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("dpi", "999999")
	_ = w.Close()

	req = httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec = httptest.NewRecorder()
	uploadHandler(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("uploadHandler with huge DPI status = %d, want 400", rec.Code)
	}
}
