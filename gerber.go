package main

import (
	"bufio"
	"image"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Aperture types
const (
	ApertureCircle  = "C"
	ApertureRect    = "R"
	ApertureObround = "O"
)

// Package-level compiled regexes for Gerber parsing
var (
	reCoord = regexp.MustCompile(`([XYDIJ])([\d\.\-\+]+)`)
	reAD    = regexp.MustCompile(`%ADD(\d+)([A-Za-z0-9_.\-$]+),?([\d\.\-\+X]+)?\*%`)
	reFS    = regexp.MustCompile(`%FSLAX(\d)(\d)Y(\d)(\d)\*%`)
)

type Aperture struct {
	Type      string
	Modifiers []float64
}

type MacroPrimitive struct {
	Code      int      // >0 for Gerber primitives; -1 for variable assignment ($N=expr)
	VarNum    int      // Target variable index when Code == -1
	Expr      string   // RHS expression when Code == -1
	Modifiers []string // Expressions for primitive parameters
}

type Macro struct {
	Name       string
	Primitives []MacroPrimitive
}

type GerberState struct {
	Apertures       map[int]Aperture
	Macros          map[string]Macro
	CurrentAperture int
	X, Y            float64 // Current coordinates in file units
	FormatX         struct {
		Integer, Decimal int
	}
	FormatY struct {
		Integer, Decimal int
	}
	Units string // "MM" or "IN"
}

type GerberCommand struct {
	Type string // "DRAW", "MOVE", "FLASH", "APERTURE", "G01", "G02", "G03", "G36", "G37"
	X, Y *float64
	I, J *float64
	D    *int
}

type GerberFile struct {
	Commands []GerberCommand
	State    GerberState
}

func NewGerberFile() *GerberFile {
	return &GerberFile{
		State: GerberState{
			Apertures: make(map[int]Aperture),
			Macros:    make(map[string]Macro),
			Units:     "MM", // Default, usually set by %MO
		},
	}
}

// unitScale returns the multiplier to convert file units to millimeters.
func (gf *GerberFile) unitScale() float64 {
	if gf.State.Units == "IN" {
		return 25.4
	}
	return 1.0
}

// ParseGerber parses an RS-274X Gerber file.
func ParseGerber(filename string) (*GerberFile, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	gf := NewGerberFile()
	scanner := bufio.NewScanner(file)
	// Support long lines (e.g. dense region outlines or single-line macros) up to 4 MB.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	// Modal D-code state (D01=DRAW, D02=MOVE). Default to MOVE until D01 is seen.
	lastModalD := 2

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		// Handle Extended Parameters (%...%)
		if strings.HasPrefix(line, "%") {
			if strings.HasPrefix(line, "%FS") {
				matches := reFS.FindStringSubmatch(line)
				if len(matches) == 5 {
					gf.State.FormatX.Integer, _ = strconv.Atoi(matches[1])
					gf.State.FormatX.Decimal, _ = strconv.Atoi(matches[2])
					gf.State.FormatY.Integer, _ = strconv.Atoi(matches[3])
					gf.State.FormatY.Decimal, _ = strconv.Atoi(matches[4])
				}
			} else if strings.HasPrefix(line, "%AD") {
				matches := reAD.FindStringSubmatch(line)
				if len(matches) >= 3 {
					dCode, _ := strconv.Atoi(matches[1])
					apType := matches[2]
					var mods []float64
					if len(matches) > 3 && matches[3] != "" {
						parts := strings.Split(matches[3], "X")
						for _, p := range parts {
							val, _ := strconv.ParseFloat(p, 64)
							mods = append(mods, val)
						}
					}
					gf.State.Apertures[dCode] = Aperture{Type: apType, Modifiers: mods}
				}
			} else if strings.HasPrefix(line, "%AM") {
				gf.parseMacro(line, scanner)
			} else if strings.HasPrefix(line, "%MO") {
				if strings.Contains(line, "IN") {
					gf.State.Units = "IN"
				} else {
					gf.State.Units = "MM"
				}
			}
			continue
		}

		// Handle Standard Commands split by '*'
		parts := strings.Split(line, "*")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}

			// Ignore G04 comments
			if strings.HasPrefix(part, "G04") {
				continue
			}

			// Handle G-codes (may be standalone or prefixing a coordinate block like G01X10Y20D01)
			if strings.HasPrefix(part, "G") && len(part) >= 3 {
				gCode := part[:3]
				switch gCode {
				case "G01", "G02", "G03", "G36", "G37":
					gf.Commands = append(gf.Commands, GerberCommand{Type: gCode})
					part = strings.TrimSpace(part[3:])
					if part == "" {
						continue
					}
				case "G54":
					// Legacy aperture select prefix (e.g. G54D10)
					part = strings.TrimSpace(part[3:])
					if part == "" {
						continue
					}
				default:
					// Other G-codes (G70, G71, G74, G75, etc.)
					if gCode == "G70" {
						gf.State.Units = "IN"
					} else if gCode == "G71" {
						gf.State.Units = "MM"
					}
					continue
				}
			}

			// Handle Aperture Selection (e.g. D10*)
			if strings.HasPrefix(part, "D") && len(part) >= 2 {
				dCode, err := strconv.Atoi(part[1:])
				if err == nil && dCode >= 10 {
					gf.Commands = append(gf.Commands, GerberCommand{Type: "APERTURE", D: &dCode})
					continue
				}
			}

			// Handle Coordinates and Draw/Move/Flash commands (e.g. X100Y200D01*)
			matches := reCoord.FindAllStringSubmatch(part, -1)
			if len(matches) > 0 {
				cmd := GerberCommand{}
				hasExplicitD := false
				for _, m := range matches {
					valStr := m[2]

					switch m[1] {
					case "X":
						v := gf.parseCoordinate(valStr, gf.State.FormatX)
						cmd.X = &v
					case "Y":
						v := gf.parseCoordinate(valStr, gf.State.FormatY)
						cmd.Y = &v
					case "I":
						v := gf.parseCoordinate(valStr, gf.State.FormatX)
						cmd.I = &v
					case "J":
						v := gf.parseCoordinate(valStr, gf.State.FormatY)
						cmd.J = &v
					case "D":
						val, _ := strconv.ParseFloat(valStr, 64)
						d := int(val)
						cmd.D = &d
						hasExplicitD = true
						switch d {
						case 1:
							cmd.Type = "DRAW"
							lastModalD = 1
						case 2:
							cmd.Type = "MOVE"
							lastModalD = 2
						case 3:
							cmd.Type = "FLASH"
						}
					}
				}
				if !hasExplicitD {
					if lastModalD == 1 {
						cmd.Type = "DRAW"
					} else {
						cmd.Type = "MOVE"
					}
				}
				if cmd.Type != "" {
					gf.Commands = append(gf.Commands, cmd)
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return gf, nil
}

// parseMacro parses a multi-line or single-line %AM...*% aperture macro definition.
func (gf *GerberFile) parseMacro(firstLine string, scanner *bufio.Scanner) {
	rest := strings.TrimPrefix(firstLine, "%AM")
	var name string
	var pendingLines []string

	endsOnFirstLine := strings.HasSuffix(rest, "%")
	if idx := strings.Index(rest, "*"); idx != -1 {
		name = strings.TrimSpace(rest[:idx])
		afterStar := strings.TrimSpace(rest[idx+1:])
		if afterStar != "" && afterStar != "%" {
			pendingLines = append(pendingLines, afterStar)
		}
	} else {
		name = strings.TrimSpace(strings.TrimSuffix(rest, "%"))
	}

	var primitives []MacroPrimitive
	parseMacroChunk := func(chunk string) bool {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			return false
		}
		if chunk == "%" {
			return true
		}
		endsWithPercent := strings.HasSuffix(chunk, "%")
		chunk = strings.TrimSuffix(chunk, "%")

		for _, stmt := range strings.Split(chunk, "*") {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" || strings.HasPrefix(stmt, "0 ") || stmt == "0" {
				continue
			}
			// Variable assignment: $N=expr
			if strings.HasPrefix(stmt, "$") {
				if eqIdx := strings.Index(stmt, "="); eqIdx > 1 {
					varNum, err := strconv.Atoi(strings.TrimSpace(stmt[1:eqIdx]))
					if err == nil && varNum > 0 {
						primitives = append(primitives, MacroPrimitive{
							Code:   -1,
							VarNum: varNum,
							Expr:   strings.TrimSpace(stmt[eqIdx+1:]),
						})
					}
				}
				continue
			}

			parts := strings.Split(stmt, ",")
			if len(parts) > 0 && parts[0] != "" {
				code, err := strconv.Atoi(strings.TrimSpace(parts[0]))
				if err == nil && code > 0 {
					mods := make([]string, 0, len(parts)-1)
					for _, p := range parts[1:] {
						mods = append(mods, strings.TrimSpace(p))
					}
					primitives = append(primitives, MacroPrimitive{Code: code, Modifiers: mods})
				}
			}
		}
		return endsWithPercent
	}

	done := false
	for _, pl := range pendingLines {
		if parseMacroChunk(pl) {
			done = true
			break
		}
	}
	if endsOnFirstLine {
		done = true
	}

	for !done && scanner.Scan() {
		if parseMacroChunk(scanner.Text()) {
			break
		}
	}

	gf.State.Macros[name] = Macro{Name: name, Primitives: primitives}
}

func (gf *GerberFile) parseCoordinate(valStr string, fmtSpec struct{ Integer, Decimal int }) float64 {
	if strings.Contains(valStr, ".") {
		val, _ := strconv.ParseFloat(valStr, 64)
		return val
	}
	val, _ := strconv.ParseFloat(valStr, 64)
	divisor := math.Pow(10, float64(fmtSpec.Decimal))
	return val / divisor
}

// macroExprParser implements a recursive-descent parser for RS-274X macro arithmetic:
// supports +, -, unary +/-, x/X/*, /, parentheses, $N variables, and float literals.
type macroExprParser struct {
	s    string
	pos  int
	vars map[int]float64
}

func (p *macroExprParser) skipSpaces() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *macroExprParser) parseExpr() float64 {
	val := p.parseTerm()
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op == '+' {
			p.pos++
			val += p.parseTerm()
		} else if op == '-' {
			p.pos++
			val -= p.parseTerm()
		} else {
			break
		}
	}
	return val
}

func (p *macroExprParser) parseTerm() float64 {
	val := p.parseUnary()
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op == 'x' || op == 'X' || op == '*' {
			p.pos++
			val *= p.parseUnary()
		} else if op == '/' {
			p.pos++
			rhs := p.parseUnary()
			if rhs != 0 {
				val /= rhs
			} else {
				val = 0
			}
		} else {
			break
		}
	}
	return val
}

func (p *macroExprParser) parseUnary() float64 {
	p.skipSpaces()
	if p.pos < len(p.s) {
		if p.s[p.pos] == '+' {
			p.pos++
			return p.parseUnary()
		}
		if p.s[p.pos] == '-' {
			p.pos++
			return -p.parseUnary()
		}
	}
	return p.parsePrimary()
}

func (p *macroExprParser) parsePrimary() float64 {
	p.skipSpaces()
	if p.pos >= len(p.s) {
		return 0
	}

	if p.s[p.pos] == '(' {
		p.pos++
		val := p.parseExpr()
		p.skipSpaces()
		if p.pos < len(p.s) && p.s[p.pos] == ')' {
			p.pos++
		}
		return val
	}

	if p.s[p.pos] == '$' {
		p.pos++
		start := p.pos
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
		}
		varNum, err := strconv.Atoi(p.s[start:p.pos])
		if err == nil {
			return p.vars[varNum]
		}
		return 0
	}

	start := p.pos
	hasDot := false
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		if ch >= '0' && ch <= '9' {
			p.pos++
		} else if ch == '.' && !hasDot {
			hasDot = true
			p.pos++
		} else {
			break
		}
	}
	val, _ := strconv.ParseFloat(p.s[start:p.pos], 64)
	return val
}

// evaluateMacroExpression evaluates a macro expression using the provided parameter slice ($1..$N).
func evaluateMacroExpression(expr string, params []float64) float64 {
	vars := make(map[int]float64, len(params))
	for i, v := range params {
		vars[i+1] = v
	}
	return evaluateMacroExpressionWithVars(expr, vars)
}

func evaluateMacroExpressionWithVars(expr string, vars map[int]float64) float64 {
	p := &macroExprParser{s: strings.TrimSpace(expr), vars: vars}
	return p.parseExpr()
}

// rotatePoint rotates a point (x, y) around the origin by angleDegrees (CCW).
func rotatePoint(x, y, angleDegrees float64) (float64, float64) {
	if angleDegrees == 0 {
		return x, y
	}
	angleRad := angleDegrees * math.Pi / 180.0
	cosA := math.Cos(angleRad)
	sinA := math.Sin(angleRad)
	return x*cosA - y*sinA, x*sinA + y*cosA
}

// Bounds represents a 2D bounding box, always in millimeters.
type Bounds struct {
	MinX, MinY, MaxX, MaxY float64
}

// CalculateBounds returns the bounding box of all geometry in millimeters.
func (gf *GerberFile) CalculateBounds() Bounds {
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)

	scale := gf.unitScale()

	updateBounds := func(x, y float64) {
		xm := x * scale
		ym := y * scale
		if xm < minX {
			minX = xm
		}
		if ym < minY {
			minY = ym
		}
		if xm > maxX {
			maxX = xm
		}
		if ym > maxY {
			maxY = ym
		}
	}

	curX, curY := 0.0, 0.0
	interpolationMode := "G01"

	for _, cmd := range gf.Commands {
		if cmd.Type == "G01" || cmd.Type == "G02" || cmd.Type == "G03" {
			interpolationMode = cmd.Type
			continue
		}

		prevX, prevY := curX, curY
		if cmd.X != nil {
			curX = *cmd.X
		}
		if cmd.Y != nil {
			curY = *cmd.Y
		}

		switch cmd.Type {
		case "FLASH":
			updateBounds(curX, curY)
		case "DRAW":
			updateBounds(prevX, prevY)
			updateBounds(curX, curY)
			if interpolationMode == "G02" || interpolationMode == "G03" {
				// Sample arc so curved bulges are included in bounds
				iVal, jVal := 0.0, 0.0
				if cmd.I != nil {
					iVal = *cmd.I
				}
				if cmd.J != nil {
					jVal = *cmd.J
				}
				cx, cy := prevX+iVal, prevY+jVal
				radius := math.Hypot(iVal, jVal)
				startA, endA := arcAngles(prevX, prevY, curX, curY, cx, cy, interpolationMode)
				const samples = 32
				for s := 1; s < samples; s++ {
					t := float64(s) / float64(samples)
					a := startA + t*(endA-startA)
					updateBounds(cx+radius*math.Cos(a), cy+radius*math.Sin(a))
				}
			}
		}
	}

	if math.IsInf(minX, 1) {
		minX, minY = 0, 0
		maxX, maxY = 10, 10
	}

	// Add 2mm padding
	const paddingMM = 2.0
	minX -= paddingMM
	minY -= paddingMM
	maxX += paddingMM
	maxY += paddingMM

	return Bounds{MinX: minX, MinY: minY, MaxX: maxX, MaxY: maxY}
}

func arcAngles(prevX, prevY, curX, curY, centerX, centerY float64, mode string) (float64, float64) {
	startAngle := math.Atan2(prevY-centerY, prevX-centerX)
	endAngle := math.Atan2(curY-centerY, curX-centerX)

	if mode == "G03" { // CCW
		if endAngle <= startAngle {
			endAngle += 2 * math.Pi
		}
	} else { // G02 CW
		if startAngle <= endAngle {
			startAngle += 2 * math.Pi
		}
	}
	return startAngle, endAngle
}

// Render rasterizes the parsed Gerber commands into a grayscale image
// (0 = solid stencil material, 255 = aperture/cutout hole).
// bounds, if non-nil, must be in millimeters.
func (gf *GerberFile) Render(dpi float64, bounds *Bounds) *image.Gray {
	var b Bounds
	if bounds != nil {
		b = *bounds
	} else {
		b = gf.CalculateBounds()
	}

	widthMM := b.MaxX - b.MinX
	heightMM := b.MaxY - b.MinY

	pixelPerMM := dpi / 25.4
	unitToMM := gf.unitScale()
	apScale := unitToMM * pixelPerMM // Converts file units directly to pixels

	imgWidth := int(math.Ceil(widthMM * pixelPerMM))
	imgHeight := int(math.Ceil(heightMM * pixelPerMM))
	if imgWidth < 1 {
		imgWidth = 1
	}
	if imgHeight < 1 {
		imgHeight = 1
	}

	// image.NewGray initializes all pixels to 0 (black = stencil material).
	img := image.NewGray(image.Rect(0, 0, imgWidth, imgHeight))

	// Convert Gerber coordinates (in file units) to pixel coordinates.
	// Note: Y is flipped so the raster image is right-side-up when inspected as PNG.
	// See GenerateMeshFromImages for how this relates to STL orientation.
	toPix := func(x, y float64) (int, int) {
		xm := x * unitToMM
		ym := y * unitToMM
		px := int(math.Round((xm - b.MinX) * pixelPerMM))
		py := int(math.Round((heightMM - (ym - b.MinY)) * pixelPerMM))
		return px, py
	}

	curX, curY := 0.0, 0.0
	curDCode := 0
	interpolationMode := "G01"
	inRegion := false
	var regionContour [][2]int

	flushRegionContour := func() {
		if len(regionContour) >= 3 {
			drawFilledPolygon(img, regionContour)
		}
		regionContour = regionContour[:0]
	}

	for _, cmd := range gf.Commands {
		switch cmd.Type {
		case "APERTURE":
			curDCode = *cmd.D
			continue
		case "G01", "G02", "G03":
			interpolationMode = cmd.Type
			continue
		case "G36":
			inRegion = true
			regionContour = regionContour[:0]
			continue
		case "G37":
			flushRegionContour()
			inRegion = false
			continue
		}

		prevX, prevY := curX, curY
		if cmd.X != nil {
			curX = *cmd.X
		}
		if cmd.Y != nil {
			curY = *cmd.Y
		}

		if inRegion {
			switch cmd.Type {
			case "MOVE":
				flushRegionContour()
				px, py := toPix(curX, curY)
				regionContour = append(regionContour, [2]int{px, py})
			case "DRAW":
				if len(regionContour) == 0 {
					px, py := toPix(prevX, prevY)
					regionContour = append(regionContour, [2]int{px, py})
				}
				if interpolationMode == "G01" {
					px, py := toPix(curX, curY)
					regionContour = append(regionContour, [2]int{px, py})
				} else {
					iVal, jVal := 0.0, 0.0
					if cmd.I != nil {
						iVal = *cmd.I
					}
					if cmd.J != nil {
						jVal = *cmd.J
					}
					centerX := prevX + iVal
					centerY := prevY + jVal
					radius := math.Hypot(iVal, jVal)
					startAngle, endAngle := arcAngles(prevX, prevY, curX, curY, centerX, centerY, interpolationMode)
					arcLen := math.Abs(endAngle-startAngle) * radius
					steps := int(arcLen * apScale * 2)
					if steps < 10 {
						steps = 10
					}
					for s := 1; s <= steps; s++ {
						t := float64(s) / float64(steps)
						angle := startAngle + t*(endAngle-startAngle)
						px, py := toPix(centerX+radius*math.Cos(angle), centerY+radius*math.Sin(angle))
						regionContour = append(regionContour, [2]int{px, py})
					}
				}
			}
			continue
		}

		if cmd.Type == "FLASH" {
			ap, ok := gf.State.Apertures[curDCode]
			if ok {
				cx, cy := toPix(curX, curY)
				gf.drawAperture(img, cx, cy, ap, apScale)
			}
		} else if cmd.Type == "DRAW" {
			ap, ok := gf.State.Apertures[curDCode]
			if ok {
				if interpolationMode == "G01" {
					x1, y1 := toPix(prevX, prevY)
					x2, y2 := toPix(curX, curY)
					gf.drawLine(img, x1, y1, x2, y2, ap, apScale)
				} else {
					iVal, jVal := 0.0, 0.0
					if cmd.I != nil {
						iVal = *cmd.I
					}
					if cmd.J != nil {
						jVal = *cmd.J
					}

					centerX := prevX + iVal
					centerY := prevY + jVal
					radius := math.Hypot(iVal, jVal)
					startAngle, endAngle := arcAngles(prevX, prevY, curX, curY, centerX, centerY, interpolationMode)

					arcLen := math.Abs(endAngle-startAngle) * radius
					steps := int(arcLen * apScale * 2)
					if steps < 10 {
						steps = 10
					}

					for s := 0; s <= steps; s++ {
						t := float64(s) / float64(steps)
						angle := startAngle + t*(endAngle-startAngle)
						px := centerX + radius*math.Cos(angle)
						py := centerY + radius*math.Sin(angle)

						ix, iy := toPix(px, py)
						gf.drawAperture(img, ix, iy, ap, apScale)
					}
				}
			}
		}
	}

	return img
}

func (gf *GerberFile) drawAperture(img *image.Gray, x, y int, ap Aperture, scale float64) {
	switch ap.Type {
	case ApertureCircle:
		if len(ap.Modifiers) > 0 {
			radius := int(math.Round((ap.Modifiers[0] * scale) / 2))
			drawCircle(img, x, y, radius)
		}
		return
	case ApertureRect:
		if len(ap.Modifiers) >= 2 {
			w := int(math.Round(ap.Modifiers[0] * scale))
			h := int(math.Round(ap.Modifiers[1] * scale))
			drawRect(img, x-w/2, y-h/2, x-w/2+w, y-h/2+h)
		}
		return
	case ApertureObround:
		if len(ap.Modifiers) >= 2 {
			w := int(math.Round(ap.Modifiers[0] * scale))
			h := int(math.Round(ap.Modifiers[1] * scale))
			if w == h {
				drawCircle(img, x, y, w/2)
			} else if w > h {
				rectW := w - h
				drawRect(img, x-rectW/2, y-h/2, x-rectW/2+rectW, y-h/2+h)
				drawCircle(img, x-rectW/2, y, h/2)
				drawCircle(img, x+rectW/2, y, h/2)
			} else {
				rectH := h - w
				drawRect(img, x-w/2, y-rectH/2, x-w/2+w, y-rectH/2+rectH)
				drawCircle(img, x, y-rectH/2, w/2)
				drawCircle(img, x, y+rectH/2, w/2)
			}
		}
		return
	}

	// Check for Macros
	if macro, ok := gf.State.Macros[ap.Type]; ok {
		vars := make(map[int]float64, len(ap.Modifiers))
		for i, v := range ap.Modifiers {
			vars[i+1] = v
		}

		for _, prim := range macro.Primitives {
			if prim.Code == -1 {
				vars[prim.VarNum] = evaluateMacroExpressionWithVars(prim.Expr, vars)
				continue
			}

			switch prim.Code {
			case 1: // Circle: Exposure, Diameter, CenterX, CenterY [, Rotation]
				if len(prim.Modifiers) >= 4 {
					exposure := evaluateMacroExpressionWithVars(prim.Modifiers[0], vars)
					if exposure == 0 {
						break
					}
					dia := evaluateMacroExpressionWithVars(prim.Modifiers[1], vars)
					cx := evaluateMacroExpressionWithVars(prim.Modifiers[2], vars)
					cy := evaluateMacroExpressionWithVars(prim.Modifiers[3], vars)
					if len(prim.Modifiers) >= 5 {
						rot := evaluateMacroExpressionWithVars(prim.Modifiers[4], vars)
						cx, cy = rotatePoint(cx, cy, rot)
					}

					px := int(math.Round(cx * scale))
					py := int(math.Round(cy * scale))
					radius := int(math.Round((dia * scale) / 2))
					drawCircle(img, x+px, y-py, radius)
				}
			case 4: // Outline (Polygon): Exposure, NumVertices (N), X0, Y0, ..., XN, YN, Rotation
				// Per RS-274X, there are N+1 coordinate pairs (closing point repeats start point).
				if len(prim.Modifiers) >= 3 {
					exposure := evaluateMacroExpressionWithVars(prim.Modifiers[0], vars)
					if exposure == 0 {
						break
					}
					n := int(evaluateMacroExpressionWithVars(prim.Modifiers[1], vars))
					if n < 2 {
						break
					}

					numPoints := n + 1
					var rotation float64
					if len(prim.Modifiers) >= 2+numPoints*2+1 {
						rotation = evaluateMacroExpressionWithVars(prim.Modifiers[2+numPoints*2], vars)
					} else if len(prim.Modifiers) >= 2+numPoints*2 {
						rotation = 0
					} else if len(prim.Modifiers) >= 2+n*2+1 {
						// Fallback for non-compliant macros that omit the closing point
						numPoints = n
						rotation = evaluateMacroExpressionWithVars(prim.Modifiers[2+n*2], vars)
					} else {
						break
					}

					vertices := make([][2]int, numPoints)
					for i := 0; i < numPoints; i++ {
						vx := evaluateMacroExpressionWithVars(prim.Modifiers[2+i*2], vars)
						vy := evaluateMacroExpressionWithVars(prim.Modifiers[2+i*2+1], vars)
						vx, vy = rotatePoint(vx, vy, rotation)
						vertices[i] = [2]int{
							x + int(math.Round(vx*scale)),
							y - int(math.Round(vy*scale)),
						}
					}
					drawFilledPolygon(img, vertices)
				}
			case 20: // Vector Line: Exposure, Width, StartX, StartY, EndX, EndY, Rotation
				if len(prim.Modifiers) >= 7 {
					exposure := evaluateMacroExpressionWithVars(prim.Modifiers[0], vars)
					if exposure == 0 {
						break
					}
					width := evaluateMacroExpressionWithVars(prim.Modifiers[1], vars)
					startX := evaluateMacroExpressionWithVars(prim.Modifiers[2], vars)
					startY := evaluateMacroExpressionWithVars(prim.Modifiers[3], vars)
					endX := evaluateMacroExpressionWithVars(prim.Modifiers[4], vars)
					endY := evaluateMacroExpressionWithVars(prim.Modifiers[5], vars)
					rotation := evaluateMacroExpressionWithVars(prim.Modifiers[6], vars)

					startX, startY = rotatePoint(startX, startY, rotation)
					endX, endY = rotatePoint(endX, endY, rotation)

					dx := endX - startX
					dy := endY - startY
					length := math.Hypot(dx, dy)

					if length > 0 {
						perpX := -dy / length * width / 2
						perpY := dx / length * width / 2

						vertices := [][2]int{
							{x + int(math.Round((startX-perpX)*scale)), y - int(math.Round((startY-perpY)*scale))},
							{x + int(math.Round((startX+perpX)*scale)), y - int(math.Round((startY+perpY)*scale))},
							{x + int(math.Round((endX+perpX)*scale)), y - int(math.Round((endY+perpY)*scale))},
							{x + int(math.Round((endX-perpX)*scale)), y - int(math.Round((endY-perpY)*scale))},
						}
						drawFilledPolygon(img, vertices)
					}
				}
			case 21: // Center Line (Rect): Exposure, Width, Height, CenterX, CenterY, Rotation
				if len(prim.Modifiers) >= 6 {
					exposure := evaluateMacroExpressionWithVars(prim.Modifiers[0], vars)
					if exposure == 0 {
						break
					}
					width := evaluateMacroExpressionWithVars(prim.Modifiers[1], vars)
					height := evaluateMacroExpressionWithVars(prim.Modifiers[2], vars)
					cx := evaluateMacroExpressionWithVars(prim.Modifiers[3], vars)
					cy := evaluateMacroExpressionWithVars(prim.Modifiers[4], vars)
					rot := evaluateMacroExpressionWithVars(prim.Modifiers[5], vars)

					halfW := width / 2
					halfH := height / 2
					corners := [4][2]float64{
						{-halfW, -halfH},
						{halfW, -halfH},
						{halfW, halfH},
						{-halfW, halfH},
					}

					vertices := make([][2]int, 4)
					for i, corner := range corners {
						rx, ry := rotatePoint(corner[0], corner[1], rot)
						rx += cx
						ry += cy
						vertices[i] = [2]int{
							x + int(math.Round(rx*scale)),
							y - int(math.Round(ry*scale)),
						}
					}
					drawFilledPolygon(img, vertices)
				}
			}
		}
	}
}

func drawRect(img *image.Gray, x0, y0, x1, y1 int) {
	b := img.Bounds()
	if x0 < b.Min.X {
		x0 = b.Min.X
	}
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if x1 > b.Max.X {
		x1 = b.Max.X
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	for y := y0; y < y1; y++ {
		rowOffset := (y - b.Min.Y) * img.Stride
		for x := x0; x < x1; x++ {
			img.Pix[rowOffset+(x-b.Min.X)] = 255
		}
	}
}

func drawCircle(img *image.Gray, x0, y0, r int) {
	b := img.Bounds()
	if r <= 0 {
		if x0 >= b.Min.X && x0 < b.Max.X && y0 >= b.Min.Y && y0 < b.Max.Y {
			img.Pix[(y0-b.Min.Y)*img.Stride+(x0-b.Min.X)] = 255
		}
		return
	}
	r2 := r * r
	yMin := y0 - r
	yMax := y0 + r
	if yMin < b.Min.Y {
		yMin = b.Min.Y
	}
	if yMax >= b.Max.Y {
		yMax = b.Max.Y - 1
	}
	for py := yMin; py <= yMax; py++ {
		dy := py - y0
		dxMax := int(math.Sqrt(float64(r2 - dy*dy)))
		xMin := x0 - dxMax
		xMax := x0 + dxMax
		if xMin < b.Min.X {
			xMin = b.Min.X
		}
		if xMax >= b.Max.X {
			xMax = b.Max.X - 1
		}
		rowOffset := (py - b.Min.Y) * img.Stride
		for px := xMin; px <= xMax; px++ {
			img.Pix[rowOffset+(px-b.Min.X)] = 255
		}
	}
}

func drawFilledPolygon(img *image.Gray, vertices [][2]int) {
	if len(vertices) < 3 {
		return
	}

	b := img.Bounds()
	minY, maxY := vertices[0][1], vertices[0][1]
	for _, v := range vertices {
		if v[1] < minY {
			minY = v[1]
		}
		if v[1] > maxY {
			maxY = v[1]
		}
	}
	if minY < b.Min.Y {
		minY = b.Min.Y
	}
	if maxY >= b.Max.Y {
		maxY = b.Max.Y - 1
	}

	var intersections []int
	for y := minY; y <= maxY; y++ {
		intersections = intersections[:0]

		for i := 0; i < len(vertices); i++ {
			j := (i + 1) % len(vertices)
			y1, y2 := vertices[i][1], vertices[j][1]
			x1, x2 := vertices[i][0], vertices[j][0]

			if (y1 <= y && y < y2) || (y2 <= y && y < y1) {
				x := x1 + (y-y1)*(x2-x1)/(y2-y1)
				intersections = append(intersections, x)
			}
		}

		sort.Ints(intersections)

		rowOffset := (y - b.Min.Y) * img.Stride
		for i := 0; i < len(intersections)-1; i += 2 {
			x1 := intersections[i]
			x2 := intersections[i+1]
			if x1 < b.Min.X {
				x1 = b.Min.X
			}
			if x2 >= b.Max.X {
				x2 = b.Max.X - 1
			}
			for x := x1; x <= x2; x++ {
				img.Pix[rowOffset+(x-b.Min.X)] = 255
			}
		}
	}
}

func (gf *GerberFile) drawLine(img *image.Gray, x1, y1, x2, y2 int, ap Aperture, scale float64) {
	dx := float64(x2 - x1)
	dy := float64(y2 - y1)
	dist := math.Hypot(dx, dy)
	steps := int(math.Ceil(dist))

	if steps == 0 {
		gf.drawAperture(img, x1, y1, ap, scale)
		return
	}

	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		x := int(math.Round(float64(x1) + t*dx))
		y := int(math.Round(float64(y1) + t*dy))
		gf.drawAperture(img, x, y, ap, scale)
	}
}
