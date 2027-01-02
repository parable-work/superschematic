package rawbodycheckapi_test

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	api "example.com/uploads"
	"example.com/uploads/scalars"
)

func TestCustomUpload(t *testing.T) {
	var body, encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 3, 4))); err != nil {
		t.Fatal(err)
	}
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("photo", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(encoded.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/photo", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	files, err := api.ParseMultipleFileUploads(request, []api.FileUploadFieldConfig{{Name: "photo", Required: true, Config: api.FileUploadConfig{MaxSize: 4096}}})
	if err != nil {
		t.Fatal(err)
	}
	var photo *scalars.UploadedFile = files["photo"]
	if photo == nil || photo.Filename != "photo.png" {
		t.Fatal("missing photo")
	}
	if _, err := api.ExtractImageUploadMetadata(photo); err != nil {
		t.Fatal(err)
	}
	if err := api.ExtractAndSetImageDimensions(photo); err != nil {
		t.Fatal(err)
	}
	if photo.Reads != 2 || photo.Width == nil || *photo.Width != 3 || photo.Height == nil || *photo.Height != 4 {
		t.Fatalf("custom reader or dimensions lost: %+v", photo)
	}
	data, err := io.ReadAll(photo.Data)
	if err != nil || !bytes.Equal(data, encoded.Bytes()) {
		t.Fatalf("reader not restored: %v", err)
	}
	if err := api.CloseFileUploads(files); err != nil {
		t.Fatal(err)
	}
}
