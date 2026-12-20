package render

import (
	"math"

	gfxcolor "github.com/go-gfx/gfx/color"
	"github.com/go-pdfkit/reader"
	"image/color"
)

// A space is a colour space: how many numbers name a colour in it, and how to
// turn those numbers into something that can be put on a screen.
type space struct {
	name       reader.Name
	components int
	// convert turns the operands of a colour operator into a colour.
	convert func(v []float64) color.RGBA
	// lookup, for an indexed space, is the table the index reads from.
	lookup []byte
	// base, for an indexed space, is what the table holds.
	base *space
	// pattern reports a space whose marks come from a pattern rather than
	// from numbers.
	pattern bool
	// under, for a Pattern space, is the space an uncoloured pattern's own
	// colour is given in.
	under *space
	// labRange, for a Lab space, is the range of its two opponent axes. It is
	// kept because an image with no /Decode array of its own decodes against
	// it; see decodeArray.
	labRange *[4]float64
}

// The device spaces, which every file may use without saying anything first.
var (
	deviceGray   = &space{name: "DeviceGray", components: 1, convert: grayToRGBA}
	deviceRGB    = &space{name: "DeviceRGB", components: 3, convert: rgbToRGBA}
	deviceCMYK   = &space{name: "DeviceCMYK", components: 4, convert: cmykToRGBA}
	patternSpace = &space{name: "Pattern", components: 1, convert: grayToRGBA, pattern: true}
)

// initial is the colour a space starts at: black, in whatever way it says it.
func (s *space) initial() color.RGBA {
	v := make([]float64, s.components)
	if s.name == "DeviceCMYK" {
		v[3] = 1
	}
	return s.convert(v)
}

// grayToRGBA reads one number as a level of grey.
func grayToRGBA(v []float64) color.RGBA {
	g := channel(v, 0)
	return color.RGBA{R: g, G: g, B: g, A: 255}
}

// rgbToRGBA reads three numbers as red, green and blue.
func rgbToRGBA(v []float64) color.RGBA {
	return color.RGBA{R: channel(v, 0), G: channel(v, 1), B: channel(v, 2), A: 255}
}

// cmykToRGBA reads four numbers as cyan, magenta, yellow and black.
func cmykToRGBA(v []float64) color.RGBA {
	r, g, b := gfxcolor.CMYKToSRGBWebCoated(gfxcolor.CMYK{
		C: clamp01(at(v, 0)), M: clamp01(at(v, 1)),
		Y: clamp01(at(v, 2)), K: clamp01(at(v, 3)),
	})
	return color.RGBA{R: byteOf(r), G: byteOf(g), B: byteOf(b), A: 255}
}

// at reads one operand, or zero when there are not that many.
func at(v []float64, i int) float64 {
	if i >= len(v) {
		return 0
	}
	return v[i]
}

// channel reads one operand as a byte of colour.
// byteOf clamps what it is given, so this does not clamp it first: on a page
// of sampled colour that second pass was a third of the time spent drawing.
func channel(v []float64, i int) uint8 { return byteOf(at(v, i)) }

// clamp01 holds a number between nothing and everything.
//
// The builtins rather than math.Min and math.Max: they answer the same thing
// on every value, NaN and negative zero included -- there is a test for that
// -- and the compiler puts them inline where the package versions are a call
// into assembly. On a page whose colour is sampled per pixel, those calls were
// 32% of everything.
func clamp01(v float64) float64 { return min(1, max(0, v)) }

// byteOf turns a fraction into one of the 256 levels a screen has.
func byteOf(v float64) uint8 { return uint8(math.Round(clamp01(v) * 255)) }

// colourSpace works out what a name or an array in a resource dictionary
// means. An unknown space reads as grey, which is the least surprising thing
// to draw in.
func (r *renderer) colourSpace(o reader.Object, resources reader.Dict, depth int) *space {
	if depth > 8 {
		return deviceGray
	}
	o = r.resolve(o)
	if name, ok := reader.ToName(o); ok {
		if s := deviceSpace(name); s != nil {
			return s
		}
		// A name that is not a device space names one in the resources.
		entry := r.named(resources, "ColorSpace", name)
		if entry == nil || entry.Kind() == reader.KindNull {
			return deviceGray
		}
		return r.colourSpace(entry, resources, depth+1)
	}
	arr, ok := reader.ToArray(o)
	if !ok || len(arr) == 0 {
		return deviceGray
	}
	family, _ := reader.ToName(r.resolve(arr[0]))
	return r.colourSpaceArray(family, arr, resources, depth)
}

// colourSpaceArray reads the array forms, which is where every space that
// needs saying more than its name lives.
func (r *renderer) colourSpaceArray(family reader.Name, arr reader.Array, resources reader.Dict, depth int) *space {
	switch family {
	case "ICCBased":
		// The profile is READ where it is arithmetic, and where it is not, how
		// many components it has decides how its numbers are read -- which is
		// what the specification says to fall back on.
		if len(arr) > 1 {
			if st, ok := reader.ToStream(r.resolve(arr[1])); ok {
				n, _ := reader.ToInt(r.resolve(st.Dict.Get("N")))
				sp := r.iccCached(arr[1], st, int(n))
				if sp != nil {
					return sp
				}
				if n > 0 {
					return byComponents(int(n))
				}
			}
		}
		return deviceRGB
	case "CalRGB":
		return r.calRGBSpace(arr)
	case "CalGray":
		return r.calGraySpace(arr)
	case "Lab":
		return r.labSpace(arr)
	case "Indexed":
		return r.indexedSpace(arr, resources, depth)
	case "Separation", "DeviceN":
		return r.separationSpace(family, arr, resources, depth)
	case "Pattern":
		// A Pattern space may name the space an uncoloured pattern's own
		// colour is given in.
		if len(arr) > 1 {
			if under := r.colourSpace(arr[1], resources, depth+1); under != nil && !under.pattern {
				return &space{name: "Pattern", components: under.components, convert: grayToRGBA, pattern: true, under: under}
			}
		}
		return patternSpace
	case "DeviceGray", "DeviceRGB", "DeviceCMYK":
		return deviceSpace(family)
	}
	return deviceGray
}

// deviceSpace reports the space a device name means, or nil.
func deviceSpace(name reader.Name) *space {
	switch name {
	case "DeviceGray", "G", "CalGray":
		return deviceGray
	case "DeviceRGB", "RGB", "CalRGB":
		return deviceRGB
	case "DeviceCMYK", "CMYK":
		return deviceCMYK
	case "Pattern":
		return patternSpace
	}
	return nil
}

// byComponents picks the device space that reads that many numbers.
func byComponents(n int) *space {
	switch n {
	case 1:
		return deviceGray
	case 4:
		return deviceCMYK
	}
	return deviceRGB
}

// indexedSpace reads one number as a row of a table of colours.
func (r *renderer) indexedSpace(arr reader.Array, resources reader.Dict, depth int) *space {
	if len(arr) < 4 {
		return deviceGray
	}
	base := r.colourSpace(arr[1], resources, depth+1)
	table := r.lookupTable(arr[3])
	s := &space{name: "Indexed", components: 1, lookup: table, base: base}
	// comps is the row of the table being read, kept from one pixel to the next.
	var comps []float64
	s.convert = func(v []float64) color.RGBA {
		i := int(math.Round(at(v, 0)))
		if i < 0 {
			i = 0
		}
		start := i * base.components
		if start+base.components > len(table) {
			return color.RGBA{A: 255}
		}
		comps = zeroed(comps, base.components)
		for k := range comps {
			comps[k] = float64(table[start+k]) / 255
		}
		return base.convert(comps)
	}
	return s
}

// lookupTable reads an indexed space's table, which a file may write as a
// string or as a stream.
func (r *renderer) lookupTable(o reader.Object) []byte {
	resolved := r.resolve(o)
	if s, ok := reader.ToString(resolved); ok {
		return s
	}
	if stream, ok := reader.ToStream(resolved); ok {
		data, img, err := r.salvaged(stream)
		if err == nil && img == "" {
			return data
		}
	}
	return nil
}

// separationSpace reads one or more tints and puts them through the tint
// transform, which is a function saying what those tints actually look like in
// some other space. A space whose transform cannot be read falls back on
// taking a tint of one for full ink and a tint of nothing for none, which is
// right for the common case of a single spot colour standing in for black.
func (r *renderer) separationSpace(family reader.Name, arr reader.Array, resources reader.Dict, depth int) *space {
	n := 1
	if family == "DeviceN" {
		if names, ok := reader.ToArray(r.resolve(arr[1])); ok {
			n = len(names)
		}
	}
	if n < 1 {
		n = 1
	}
	if len(arr) >= 4 {
		if alt := r.colourSpace(arr[2], resources, depth+1); alt != nil && !alt.pattern {
			if tint := r.readFunction(arr[3], 0); tint != nil && tint.outputs() == alt.components {
				return &space{name: family, components: n, convert: func(v []float64) color.RGBA {
					return alt.convert(tint.eval(v))
				}}
			}
		}
	}
	return &space{name: family, components: n, convert: func(v []float64) color.RGBA {
		tint := 0.0
		for i := 0; i < n; i++ {
			tint = math.Max(tint, clamp01(at(v, i)))
		}
		g := byteOf(1 - tint)
		return color.RGBA{R: g, G: g, B: g, A: 255}
	}}
}

// iccCached reads an ICCBased profile once per object.
//
// Reading one means decompressing the stream and parsing it, and a file names the
// same space everywhere: see renderer.iccSpaces for what that cost on one page.
// The key is the object the profile came from, so a hit cannot be another
// profile's. An entry written inline rather than by reference has no key and is
// read every time, which is the same as before and is cheap in practice -- an
// inline profile is one document's one-off.
func (r *renderer) iccCached(entry reader.Object, st *reader.Stream, n int) *space {
	ref, ok := entry.(reader.Ref)
	if !ok || r.iccSpaces == nil {
		return r.iccSpace(st, n)
	}
	if sp, seen := r.iccSpaces[ref.Num]; seen {
		return sp
	}
	sp := r.iccSpace(st, n)
	r.iccSpaces[ref.Num] = sp
	return sp
}
