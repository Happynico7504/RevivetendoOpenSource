package main

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
)

// userPhotosFullMaxEdge / userPhotosThumbMaxEdge: unlike Juxt's game
// screenshots (fixed resolutions per title), these are arbitrary photos
// from a real camera/SD card, so there's nothing to validate against -
// just cap the long edge so a multi-megapixel photo doesn't balloon S3
// usage or the in-game picker's thumbnail grid.
const (
	userPhotosFullMaxEdge  = 1600
	userPhotosThumbMaxEdge = 320
)

// processUserPhoto decodes an arbitrary JPEG or PNG, re-encodes it as a
// capped-size JPEG (re-encoding alone drops EXIF - Go's decoder never
// surfaces it to begin with) plus a small thumbnail.
func processUserPhoto(data []byte) (full, thumb []byte, err error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("decode: %w", err)
	}

	fullImg := resizeToMaxEdge(img, userPhotosFullMaxEdge)
	thumbImg := resizeToMaxEdge(img, userPhotosThumbMaxEdge)

	full, err = encodeJPEG(fullImg, 88)
	if err != nil {
		return nil, nil, err
	}
	thumb, err = encodeJPEG(thumbImg, 80)
	if err != nil {
		return nil, nil, err
	}
	return full, thumb, nil
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// resizeToMaxEdge scales img down (never up) so its longer edge is at most
// maxEdge, using plain nearest-neighbor sampling - good enough for photo
// thumbnails and avoids pulling in a resize dependency.
func resizeToMaxEdge(img image.Image, maxEdge int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxEdge && h <= maxEdge {
		return img
	}

	var newW, newH int
	if w >= h {
		newW = maxEdge
		newH = h * maxEdge / w
	} else {
		newH = maxEdge
		newW = w * maxEdge / h
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	for y := 0; y < newH; y++ {
		sy := b.Min.Y + y*h/newH
		for x := 0; x < newW; x++ {
			sx := b.Min.X + x*w/newW
			dst.Set(x, y, img.At(sx, sy))
		}
	}
	return dst
}
