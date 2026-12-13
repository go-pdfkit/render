// Copyright (c) 2026, the go-pdfkit/render authors
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package render

import (
	"math"

	"github.com/go-gfx/gfx/codec"
	"github.com/go-pdfkit/reader"
)

// decodeJBIG2 turns a JBIG2 stream into the packed one-bit rows the rest of
// this file already reads, so a JBIG2 image goes on to be drawn by the same
// code as any other one-bit image and a JBIG2 stencil by the same code as any
// other stencil.
//
// JBIG2 is what a scanned page's ink is stored in, and it is almost never the
// page's content: it is the /Mask that gives the high-resolution ink layer its
// shape. Counting filters by what they encode as content put it in twenty
// documents; counting the images it SHAPES put it in four thousand.
//
// The two conventions are opposite. JBIG2 sets a bit where there is ink; a
// one-bit DeviceGray sample of 0 is black, and an image mask paints where its
// sample is 0. One inversion here serves both.
func (r *renderer) decodeJBIG2(dict reader.Dict, data []byte, w, h int) []byte {
	// The stream names its own page size, and the decoder allocates that page
	// before anything compares it with the dictionary's (a 71-byte stream
	// declaring 8000x8000 cost 312 MiB). The size is read from the page-
	// information segment first, and a page that is not this image's is not
	// decoded: it would be refused after the work.
	// A page the globals have already refused answers nothing below: reserve
	// refuses every request once the account is over.
	globals := r.jbig2Globals(dict)
	// EVERY page-information segment and EVERY region, in the stream and in its
	// globals, is read and priced before the decoder runs: it allocates for the
	// last page-information segment it meets and for each region's own size, and
	// the first segment alone says nothing of either.
	room := r.room()
	ok, big, cost := jbig2Priced(data, w, h, room, true, 0)
	if ok && globals != nil {
		var gbig bool
		ok, gbig, cost = jbig2Priced(globals, w, h, room, false, cost)
		big = big || gbig
	}
	if !ok {
		// A stream the account cannot hold is a refusal of the page, as a
		// picture of any other kind is; one that is merely not this image's is
		// not drawn.
		if big {
			r.mem.over = true
		}
		return nil
	}
	// The decoder's page is four bytes a pixel for as long as it runs, and is
	// reserved for that long: the account that says the picture is one byte a
	// pixel once drawn must still hold what the decoder makes on the way.
	page := 4 * int64(w) * int64(h)
	if !r.hold(page) {
		return nil
	}
	// The globals are decoded again at every draw that names them, and what the
	// codec makes of them is not what the decoded bytes weigh: every draw pays
	// the price of the whole decode to the document's ceiling, so a page that
	// draws one picture a thousand times is refused when the thousand are too
	// much, as it is for any other image.
	r.decodeSpent(int(min(cost, math.MaxInt32)))
	// The codec's garbage is not live memory, but a page that draws the same
	// picture without end makes it without end: the prices of all the draws are
	// summed, and the page is refused when the sum passes a few times the
	// account's limit (jbig2SpendFactor).
	r.jbig2Spent += cost
	if r.mem.limit > 0 && r.jbig2Spent > jbig2SpendFactor*r.mem.limit {
		r.mem.over = true
	}
	if r.mem.over {
		r.held -= page
		r.unreserve(page)
		return nil
	}
	img, err := jbig2Decode(data, globals)
	r.held -= page
	r.unreserve(page)
	if err != nil || img == nil {
		return nil
	}
	if img.W != w || img.H != h {
		// The dictionary's size is the one the page's geometry was computed
		// from. A stream that decodes to another size is not this image.
		return nil
	}
	rowBytes := (w + 7) / 8
	out := make([]byte, rowBytes*h)
	for i := range out {
		out[i] = 0xff
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if img.Pix[(y*w+x)*4] < 128 {
				out[y*rowBytes+x/8] &^= 0x80 >> uint(x%8)
			}
		}
	}
	return out
}

// jbig2Globals returns the shared segments the stream's decode parameters name,
// which is where an encoder puts the symbol dictionary several pages draw from.
// /DecodeParms runs parallel to /Filter, so it may be one dictionary or an
// array with one entry per filter in the chain.
func (r *renderer) jbig2Globals(dict reader.Dict) []byte {
	parms := r.resolve(dict.Get("DecodeParms"))
	if arr, ok := reader.ToArray(parms); ok {
		for _, v := range arr {
			if g := r.globalsFrom(r.resolve(v)); g != nil {
				return g
			}
		}
		return nil
	}
	return r.globalsFrom(parms)
}

// globalsFrom reads the globals stream one decode-parameters dictionary names.
func (r *renderer) globalsFrom(parms reader.Object) []byte {
	d, ok := reader.ToDict(parms)
	if !ok {
		return nil
	}
	st, ok := reader.ToStream(r.resolve(d.Get("JBIG2Globals")))
	if !ok {
		return nil
	}
	// Bounded by what the account has left and held with the picture that names
	// it, like the stream's own bytes: dropPicture gives it back.
	dec := r.doc.DecodeStreamRecoveringLimit(st, r.room())
	r.decodeSpent(len(dec.Data))
	// The ceiling or the account refusing the globals is a refusal of the page,
	// not a stream that has none: the latch records it.
	r.latch(dec.Cause)
	if r.mem.over || dec.Recovered || len(dec.Data) == 0 || !r.hold(int64(len(dec.Data))) {
		return nil
	}
	return dec.Data
}

// jbig2Decode is a variable so a test can watch what happens when a decoder
// refuses, which is the case that decides whether the image is drawn wrong or
// not drawn.
//
// The decoder is reached through go-gfx/gfx/codec, which is where the fleet
// keeps its image decoders, rather than named here. It matters more than usual
// for this one: its resource limits are process-global rather than per-decode,
// so a library cannot raise them without changing them for everything else in
// the binary, and it publishes no tagged version. The day it is swapped should
// be a change in one place.
var jbig2Decode = codec.DecodeEmbeddedJBIG2

// maxJBIG2SegmentsPeeked bounds the walk over segment headers that looks for the
// page-information segment, which an embedded stream puts first.
const maxJBIG2SegmentsPeeked = 64

// jbig2PageSize reads the width and height the stream's page-information
// segment (type 48) declares, without decoding anything. ok is false when the
// walk over the first segment headers finds none, or the stream is cut short
// (ITU-T T.88 7.2: segment header, then its data).
func jbig2PageSize(data []byte) (w, h uint32, ok bool) {
	_, _ = jbig2Walk(data, maxJBIG2SegmentsPeeked, func(typ int, body []byte) bool {
		if typ != 48 {
			return false
		}
		if len(body) >= 8 {
			w, h, ok = be32(body), be32(body[4:]), true
		}
		return true
	})
	return w, h, ok
}

func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// maxJBIG2Segments bounds the walk that prices a whole stream.
const maxJBIG2Segments = 4096

// jbig2Admits reports whether a stream (or its globals) may be handed to the
// decoder for an image of w by h with room bytes left (zero: no limit). The
// decoder allocates four bytes a pixel for the page of the LAST page-
// information segment it meets and for each region at the region's own size,
// so every one is priced here, and the stream is refused when its segments
// cannot be read to the end. needPage: the stream must carry a page-information
// segment (the globals need not).
//
// big says the refusal was for size: the stream, or one segment of it, wants
// more than room holds. The globals stream is read as far as its segments go
// and is not required to end cleanly: the decoder stops where the walk does.
func jbig2Admits(data []byte, w, h int, room int64, needPage bool) (ok, big bool) {
	ok, big, _ = jbig2Priced(data, w, h, room, needPage, 0)
	return ok, big
}

// jbig2SegmentFloor is what the codec allocates for ONE segment whatever it
// holds, measured at about 128 KiB for an empty symbol dictionary (a 4000-
// segment globals stream of zero bytes cost 501 MiB) and rounded up. Every
// segment is priced at least this; TestTheWalkNeverPricesBelowTheCodec holds the
// number against the codec for every segment type.
const jbig2SegmentFloor = 160 << 10

// jbig2MaxCost is the saturation point of a price, far above any account.
const jbig2MaxCost = int64(1) << 62

// jbig2SpendFactor is how many times the account's limit the prices of all the
// JBIG2 decodes of one page may add up to.
const jbig2SpendFactor = 4

// jbig2Priced is jbig2Admits that also says what the decode is priced at: the
// floor of every segment, plus four bytes a pixel for each page-information
// segment and each region. cost is cumulative from base, so the stream and its
// globals are one account, and the whole is refused when it passes room. The
// price is an upper bound on what the codec allocates, not an estimate.
//
// A segment whose data length is 0xffffffff is refused outright. T.88 7.2.7
// allows it only for an immediate generic region of unknown length, but gobig2
// keeps parsing past such a segment of ANY type, and a walk that stopped there
// (as an earlier one did) priced less than the codec made: 105 bytes under a
// 4 MiB limit cost 312.9 MiB. The pricing walk must never be more lenient than
// the codec, and pricing an unknown length exactly would mean re-implementing
// the codec's own scan, so none is admitted.
func jbig2Priced(data []byte, w, h int, room int64, needPage bool, base int64) (ok, big bool, cost int64) {
	pages := 0
	cost = base
	charge := func(c int64) bool {
		if room > 0 && (c > room || cost > room-c) {
			big = true
			return false
		}
		if cost > jbig2MaxCost-c {
			cost = jbig2MaxCost
		} else {
			cost += c
		}
		return true
	}
	pixels := func(sw, sh uint32) int64 {
		p := uint64(sw) * uint64(sh)
		if p > uint64(jbig2MaxCost)/4 {
			return jbig2MaxCost
		}
		return int64(p) * 4
	}
	ok = true
	seen := 0
	end, unbounded := jbig2Walk(data, maxJBIG2Segments, func(typ int, body []byte) bool {
		seen++
		ok = charge(jbig2SegmentFloor)
		switch {
		case !ok:
		case typ == 48:
			pages++
			ok = len(body) >= 8 && int64(be32(body)) == int64(w) && int64(be32(body[4:])) == int64(h) && charge(pixels(be32(body), be32(body[4:])))
		case typ == 4, typ == 6, typ == 7, typ == 20, typ == 22, typ == 23, typ == 36, typ == 38, typ == 39, typ == 40, typ == 42, typ == 43:
			ok = len(body) >= 8 && charge(pixels(be32(body), be32(body[4:])))
		}
		return !ok
	})
	if !ok {
		return false, big, cost
	}
	if unbounded {
		return false, false, cost
	}
	// The codec reads every segment the stream holds, not the first 4096: a walk
	// that spent its limit without reaching the end has priced only part of what
	// the codec will make, so the stream is not handed to it.
	if !end && seen >= maxJBIG2Segments {
		return false, false, cost
	}
	if needPage && (!end || pages == 0) {
		return false, false, cost
	}
	if room > 0 && pixels(uint32(w), uint32(h)) > room {
		return false, true, cost
	}
	return true, false, cost
}

// jbig2Walk calls visit with each segment's type and data, in order, until visit
// returns true or limit segments have gone by. end is true when the stream was
// read to its end (or to a segment that runs past it, whose data visit saw as far
// as it goes), and false when a header is cut short or the limit is spent.
// unbounded is true when it met a segment of data length 0xffffffff, which it
// does not visit: the walk stops there and says so.
func jbig2Walk(data []byte, limit int, visit func(typ int, body []byte) bool) (end, unbounded bool) {
	// Offsets are int64: a count or a length read from the stream is added to
	// them before anything is compared with the stream's size, and on a 32-bit
	// int that sum wraps. Nothing is indexed until the room for it is checked.
	size := int64(len(data))
	var pos int64
	for range limit {
		if pos >= size {
			return true, false
		}
		if size-pos < 6 {
			return false, false
		}
		at := int(pos)
		flags := data[at+4]
		p := pos + 5
		// Referred-to segments: a count in the top three bits of one byte, or,
		// when that reads 7, a four-byte count and a retain bit per segment.
		refs := int64(data[at+5] >> 5)
		if refs == 7 {
			if size-p < 4 {
				return false, false
			}
			n := int64(uint32(data[p])<<24|uint32(data[p+1])<<16|uint32(data[p+2])<<8|uint32(data[p+3])) & 0x1fffffff
			refs = n
			p += 4 + (n+8)/8
		} else {
			p++
		}
		segnum := uint32(data[at])<<24 | uint32(data[at+1])<<16 | uint32(data[at+2])<<8 | uint32(data[at+3])
		width := int64(4)
		switch {
		case segnum <= 256:
			width = 1
		case segnum <= 65536:
			width = 2
		}
		p += refs * width
		if flags&0x40 != 0 {
			p += 4
		} else {
			p++
		}
		if size-p < 4 {
			return false, false
		}
		length := int64(be32(data[p:]))
		p += 4
		// An unknown length (0xffffffff) is not walked: see jbig2Priced.
		if length == 0xffffffff {
			return false, true
		}
		// A segment that runs past the stream is seen as far as the stream goes,
		// and is the last.
		stop := min(p+length, size)
		if visit(int(flags&0x3f), data[p:stop]) {
			return true, false
		}
		pos = p + length
	}
	return false, false
}
