package render

import (
	"bytes"
	"compress/zlib"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-pdfkit/reader"
)

func r19Zlib(t *testing.T, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zlib.NewWriter(&b)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A picture the dictionary declares small and the stream inflates to far more,
// drawn many times: each draw decodes it again, uncached. The decode is
// charged to the document's delivery ceiling (32 x the file + 8 MiB), so a
// small file cannot make the page decode a gigabyte through it.
func TestR19PictureDecodeIsChargedToTheDeliveryCeiling(t *testing.T) {
	const inflated, draws = 24 << 20, 40
	data := r19Zlib(t, make([]byte, inflated))
	w := reader.NewWriter("1.7")
	im := w.Add(&reader.Stream{Dict: reader.Dict{
		"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
		"Width": reader.Integer(64), "Height": reader.Integer(64),
		"ColorSpace": reader.Name("DeviceGray"), "BitsPerComponent": reader.Integer(8),
		"Filter": reader.Name("FlateDecode"),
	}, Raw: data})
	pagesRef := w.Reserve()
	page := w.Add(reader.Dict{
		"Type": reader.Name("Page"), "Parent": pagesRef,
		"MediaBox": reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(20), reader.Integer(20)},
		"Contents": w.Add(&reader.Stream{Dict: reader.Dict{},
			Raw: []byte(strings.Repeat("q 10 0 0 10 0 0 cm /Im1 Do Q\n", draws))}),
		"Resources": reader.Dict{"XObject": reader.Dict{"Im1": im}},
	})
	w.Put(pagesRef, reader.Dict{"Type": reader.Name("Pages"),
		"Kids": reader.Array{page}, "Count": reader.Integer(1)})
	out, err := w.Finish(reader.Dict{"Root": w.Add(reader.Dict{
		"Type": reader.Name("Catalog"), "Pages": pagesRef})})
	if err != nil {
		t.Fatal(err)
	}
	d, err := reader.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	_, perr := Page(d, 1, Options{})
	runtime.ReadMemStats(&m1)
	spent := m1.TotalAlloc - m0.TotalAlloc
	if perr == nil && spent > 256<<20 {
		t.Errorf("%d KB of file decoded %d MiB through the pictures, err=nil", len(out)>>10, spent>>20)
	}
	if perr != nil && !errors.Is(perr, ErrTooLarge) && !errors.Is(perr, ErrTooMuchToDecode) {
		t.Errorf("refused with %v", perr)
	}
}

// No walk of this package decodes or scans through the reader's package-level
// functions: they are charged to nothing. Every decode goes through a Document
// method, which is charged to the document's delivery ceiling.
func TestNoPackageLevelDecodeIsCalled(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no sources: %v", err)
	}
	forbidden := []string{
		"reader.Decode(", "reader.DecodeRecovering(", "reader.DecodeRecoveringBudget(",
		"reader.DecodeBudgeted(", "reader.DecodeRecoveringLimit(", "reader.DecodeStream(",
		"reader.DecodeStreamRecovering(", "reader.OperationsBudget(", "reader.NewContentScanner(",
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, bad := range forbidden {
			if bytes.Contains(src, []byte(bad)) {
				t.Errorf("%s calls %s: use the Document method, charged to the ceiling", f, bad)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("only %d sources checked", checked)
	}
}

// An inline image the ceiling refuses ends the page as over its account, and
// is not read as a page that was short.
func TestR19InlineImageTrialRefusedIsTooLarge(t *testing.T) {
	data := r19Zlib(t, r19Zlib(t, make([]byte, 40<<20)))
	var c bytes.Buffer
	for range 4 {
		c.WriteString("BI /W 1 /H 1 /CS /G /BPC 8 /F [/Fl /Fl] ID ")
		c.Write(data)
		c.WriteString(" EI\n")
	}
	d := onePage(t, [4]float64{0, 0, 20, 20}, c.String(), nil)
	if _, err := Page(d, 1, Options{}); err == nil {
		t.Errorf("the page was drawn")
	}
	d = onePage(t, [4]float64{0, 0, 20, 20}, c.String(), nil)
	if _, err := Images(d, 1); err == nil {
		t.Errorf("the pictures were listed")
	}
}
