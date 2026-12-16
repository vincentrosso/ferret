package damage

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestImageMediaType(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var pb, jb bytes.Buffer
	if err := png.Encode(&pb, img); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jb, img, nil); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		b    []byte
		want string
	}{
		"png":   {pb.Bytes(), "image/png"},
		"jpeg":  {jb.Bytes(), "image/jpeg"},
		"gif":   {[]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "image/gif"},
		"html":  {[]byte("<html><body>Access denied</body></html>"), ""},
		"empty": {nil, ""},
	}
	for name, c := range cases {
		if got := imageMediaType(c.b); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
