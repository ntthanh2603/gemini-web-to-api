package openai

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"

	"go.uber.org/zap"
)

var jpegBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}

func newImageFormatTestService(t *testing.T, image providers.Image) *OpenAIService {
	t.Helper()
	client := providers.NewVideoTestClient([]providers.ModelInfo{{ID: "gemini-3.6-flash"}}, nil)
	t.Cleanup(func() { _ = client.Close() })
	service := NewOpenAIService(client, zap.NewNop())
	service.generate = func(context.Context, string, ...providers.GenerateOption) (*providers.Response, error) {
		return &providers.Response{Images: []providers.Image{image}}, nil
	}
	return service
}

func downloadedImage() providers.Image {
	return providers.Image{
		URL:       "https://lh3.googleusercontent.com/gg-dl/abc",
		Generated: true,
		MimeType:  "image/png", // what the provider records even for a JPEG
		B64JSON:   base64.StdEncoding.EncodeToString(jpegBytes),
	}
}

// A client that omits response_format must get bytes, not Google's URL, which
// no one but this server can open.
func TestImageGenerationDefaultsToB64JSON(t *testing.T) {
	service := newImageFormatTestService(t, downloadedImage())
	resp, err := service.CreateImageGeneration(context.Background(), dto.ImageGenerationRequest{Prompt: "an apple"})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.Data[0]
	if got.B64JSON != base64.StdEncoding.EncodeToString(jpegBytes) || got.URL != "" {
		t.Fatalf("default response = %+v, want b64_json only", got)
	}
}

func TestImageGenerationURLIsADataURL(t *testing.T) {
	service := newImageFormatTestService(t, downloadedImage())
	resp, err := service.CreateImageGeneration(context.Background(), dto.ImageGenerationRequest{Prompt: "an apple", ResponseFormat: "url"})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.Data[0]
	want := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes)
	if got.URL != want || got.B64JSON != "" {
		t.Fatalf("url response = %+v, want %q", got, want)
	}
	if strings.Contains(got.URL, "googleusercontent") {
		t.Fatalf("Google's URL leaked to the client: %q", got.URL)
	}
}

func TestImageGenerationFailsWithoutBytes(t *testing.T) {
	image := downloadedImage()
	image.B64JSON = ""
	service := newImageFormatTestService(t, image)
	for _, format := range []string{"", "url", "b64_json"} {
		if _, err := service.CreateImageGeneration(context.Background(), dto.ImageGenerationRequest{Prompt: "x", ResponseFormat: format}); err == nil {
			t.Fatalf("response_format %q: no error for an image without bytes", format)
		}
	}
}

func TestBuildDataURLSniffsTheType(t *testing.T) {
	if got := buildDataURL("image/png", jpegBytes); !strings.HasPrefix(got, "data:image/jpeg;base64,") {
		t.Fatalf("JPEG bytes labelled png: %q", got)
	}
	if got := buildDataURL("image/webp", []byte("??")); !strings.HasPrefix(got, "data:image/webp;base64,") {
		t.Fatalf("unrecognised bytes must keep the recorded type: %q", got)
	}
	if got := buildDataURL("", []byte("??")); !strings.HasPrefix(got, "data:application/octet-stream;base64,") {
		t.Fatalf("unknown type: %q", got)
	}
}
