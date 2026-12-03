package peertubeimport

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"testing"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/profileimage"
)

func solidPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestNormalizeImportedDownscalesAvatarBannerAndPoster(t *testing.T) {
	cases := []struct {
		name                   string
		class                  imagenorm.Class
		srcW, srcH, maxW, maxH int
	}{
		{name: "avatar", class: actorImageNormClass(profileimage.KindAvatar), srcW: 2000, srcH: 2000, maxW: 512, maxH: 512},
		{name: "banner", class: actorImageNormClass(profileimage.KindBanner), srcW: 4000, srcH: 1000, maxW: 2048, maxH: 2048},
		{name: "poster", class: imagenorm.Poster, srcW: 3000, srcH: 2000, maxW: 1920, maxH: 1920},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ext, ok := normalizeImported(context.Background(), c.class, solidPNGBytes(t, c.srcW, c.srcH), ".png")
			if !ok || ext == "" {
				t.Fatalf("not normalised: ok=%v ext=%q", ok, ext)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Width > c.maxW || cfg.Height > c.maxH {
				t.Fatalf("stored at %dx%d, want within %dx%d", cfg.Width, cfg.Height, c.maxW, c.maxH)
			}
		})
	}
}

func TestNormalizeImportedKeepsUndecodableOriginal(t *testing.T) {
	full := solidPNGBytes(t, 64, 64)
	broken := full[:len(full)/2]
	out, ext, ok := normalizeImported(context.Background(), imagenorm.Avatar, broken, ".png")
	if ok || ext != ".png" || !bytes.Equal(out, broken) {
		t.Fatalf("original must be kept as-is: ok=%v ext=%q", ok, ext)
	}
}
