package gopdf

import (
	"bytes"
	"testing"
)

func TestMultimediaRenditionsSoundsMoviesAndAltPresentations(t *testing.T) {
	doc := New()
	if err := doc.AddRendition("", Rendition{}); err == nil {
		t.Error("expected error for empty rendition key")
	}
	if err := doc.AddRendition("intro", Rendition{
		Type: "MR",
		Name: "Intro Clip",
		Clip: &MediaClip{
			Subtype:  "MCD",
			Name:     "Intro MP4",
			MIMEType: "video/mp4",
			File:     "intro.mp4",
			Data:     []byte("FAKE_MP4_BYTES"),
		},
		PlayParams: &MediaPlayParams{Volume: 80, AutoPlay: true, RepeatCount: 2},
	}); err != nil {
		t.Fatalf("AddRendition MR: %v", err)
	}
	if err := doc.AddRendition("selector", Rendition{
		Type: "SR",
		Name: "Quality Selector",
		SubRenditions: []Rendition{
			{Type: "MR", Name: "HD"},
			{Type: "MR", Name: "SD"},
		},
	}); err != nil {
		t.Fatalf("AddRendition SR: %v", err)
	}
	if err := doc.AddAlternatePresentation("deck", AlternatePresentation{
		Type:        "SlideShow",
		Subtype:     "image/jpeg",
		Resources:   []string{"slide1.jpg", "slide2.jpg"},
		AutoAdvance: true,
		Loop:        true,
	}); err != nil {
		t.Fatalf("AddAlternatePresentation: %v", err)
	}

	p := doc.AddPage()
	p.AddScreenAnnotation(20, 20, 120, 80, "Intro Player", &Action{
		Type:          "Rendition",
		RenditionOp:   0,
		RenditionName: "Intro Clip",
	}, NoteOptions{Author: "Editor"})

	pcm := []byte{0x00, 0x40, 0x7F, 0x40, 0x00, 0xC0, 0x80, 0xC0}
	if err := p.AddSoundAnnotation(160, 20, 24, 24, SoundObject{
		SamplingRate:  22050,
		Channels:      2,
		BitsPerSample: 16,
		Encoding:      "Signed",
		Description:   "Voiceover",
		Data:          pcm,
	}, NoteOptions{}); err != nil {
		t.Fatalf("AddSoundAnnotation: %v", err)
	}
	if err := p.AddMovieAnnotation(20, 120, 160, 90, MovieObject{
		Title:        "Product Tour",
		File:         "tour.mov",
		Aspect:       [2]int{16, 9},
		Rotate:       90,
		Poster:       true,
		ShowControls: true,
		Mode:         "Repeat",
		Rate:         1.0,
		Volume:       0.9,
	}, NoteOptions{}); err != nil {
		t.Fatalf("AddMovieAnnotation: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))

	rens := r.Renditions()
	if len(rens) != 2 {
		t.Fatalf("Renditions len = %d, want 2", len(rens))
	}
	intro := rens["intro"]
	if intro.Name != "Intro Clip" || intro.Clip == nil || intro.Clip.File != "intro.mp4" ||
		string(intro.Clip.Data) != "FAKE_MP4_BYTES" || intro.PlayParams == nil ||
		intro.PlayParams.Volume != 80 || !intro.PlayParams.AutoPlay {
		t.Errorf("intro rendition = %+v", intro)
	}
	sel := rens["selector"]
	if sel.Type != "SR" || len(sel.SubRenditions) != 2 {
		t.Errorf("selector rendition = %+v", sel)
	}

	aps := r.AlternatePresentations()
	if ap, ok := aps["deck"]; !ok || ap.Subtype != "image/jpeg" || len(ap.Resources) != 2 || !ap.AutoAdvance || !ap.Loop {
		t.Errorf("AlternatePresentations = %+v", aps)
	}

	sounds, err := r.PageSounds(0)
	if err != nil || len(sounds) != 1 {
		t.Fatalf("PageSounds = %+v, err=%v", sounds, err)
	}
	if sounds[0].Sound.SamplingRate != 22050 || sounds[0].Sound.Channels != 2 ||
		sounds[0].Sound.BitsPerSample != 16 || sounds[0].Sound.Encoding != "Signed" ||
		!bytes.Equal(sounds[0].Sound.Data, pcm) {
		t.Errorf("sound = %+v", sounds[0].Sound)
	}

	movies, err := r.PageMovies(0)
	if err != nil || len(movies) != 1 {
		t.Fatalf("PageMovies = %+v, err=%v", movies, err)
	}
	m := movies[0].Movie
	if m.Title != "Product Tour" || m.File != "tour.mov" || m.Aspect != [2]int{16, 9} ||
		m.Rotate != 90 || !m.Poster || !m.ShowControls || m.Mode != "Repeat" {
		t.Errorf("movie = %+v", m)
	}

	annots, err := r.Annotations(0)
	if err != nil || len(annots) != 3 {
		t.Fatalf("Annotations len = %d, err=%v", len(annots), err)
	}
	if annots[0].Type != AnnotScreen || annots[1].Type != AnnotSound || annots[2].Type != AnnotMovie {
		t.Errorf("annot types = %v, %v, %v", annots[0].Type, annots[1].Type, annots[2].Type)
	}
}

func Test3DArtworkAndRichMediaAnnotations(t *testing.T) {
	doc := New()
	doc.SetPDF20()
	p := doc.AddPage()

	bg := RGB(240, 245, 255)
	if err := p.Add3DAnnotation(40, 40, 220, 180, Artwork3D{
		Subtype:        "PRC",
		Description:    "Engine CAD",
		Data:           []byte("PRC\x00MOCK_3D_MODEL"),
		DefaultView:    "Front",
		Interactive:    true,
		ActivationWhen: "PV",
		Views: []View3D{
			{
				ExternalName:     "Front",
				InternalName:     "v_front",
				CameraToWorld:    [12]float64{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 10},
				HasCameraMatrix:  true,
				CameraOriginDist: 10.0,
				LightingScheme:   "CAD",
				BackgroundColor:  &bg,
				Measurements: []MeasureDict{
					{Subtype: "3D", Units: "mm", Label: "Diameter", Value: 15.5},
				},
			},
		},
	}, NoteOptions{}); err != nil {
		t.Fatalf("Add3DAnnotation: %v", err)
	}

	if err := p.AddRichMediaAnnotation(300, 40, 220, 180, RichMedia{
		Description: "Demo Video",
		Assets: []RichMediaAsset{
			{Name: "clip.mp4", Data: []byte("RICH_MEDIA_BYTES")},
			{Name: "poster.png", Data: []byte("POSTER_BYTES")},
		},
		Configurations: []RichMediaConfig{
			{Name: "MainVideo", Subtype: "Video", AssetName: "clip.mp4"},
		},
		ActivateCondition:   "PV",
		DeactivateCondition: "PI",
	}, NoteOptions{}); err != nil {
		t.Fatalf("AddRichMediaAnnotation: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))

	a3d, err := r.Page3DAnnotations(0)
	if err != nil || len(a3d) != 1 {
		t.Fatalf("Page3DAnnotations = %+v, err=%v", a3d, err)
	}
	art := a3d[0].Artwork
	if art.Subtype != "PRC" || string(art.Data) != "PRC\x00MOCK_3D_MODEL" ||
		art.DefaultView != "Front" || !art.Interactive || art.ActivationWhen != "PV" ||
		len(art.Views) != 1 || art.Views[0].LightingScheme != "CAD" ||
		!art.Views[0].HasCameraMatrix || len(art.Views[0].Measurements) != 1 ||
		art.Views[0].Measurements[0].Value != 15.5 {
		t.Errorf("3D artwork = %+v", art)
	}

	rms, err := r.PageRichMediaAnnotations(0)
	if err != nil || len(rms) != 1 {
		t.Fatalf("PageRichMediaAnnotations = %+v, err=%v", rms, err)
	}
	rm := rms[0].RichMedia
	if len(rm.Assets) != 2 || rm.Assets[0].Name != "clip.mp4" || string(rm.Assets[0].Data) != "RICH_MEDIA_BYTES" ||
		len(rm.Configurations) != 1 || rm.Configurations[0].Name != "MainVideo" || rm.Configurations[0].AssetName != "clip.mp4" ||
		rm.ActivateCondition != "PV" || rm.DeactivateCondition != "PI" {
		t.Errorf("RichMedia = %+v", rm)
	}

	annots, err := r.Annotations(0)
	if err != nil || len(annots) != 2 || annots[0].Type != Annot3D || annots[1].Type != AnnotRichMedia {
		t.Errorf("annots = %+v, err=%v", annots, err)
	}
}
