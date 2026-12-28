package releasepair

import (
	"strings"
	"testing"
)

func TestCanonicalPlatform__mapsOnlyTheSupportedPlatformSet(t *testing.T) {
	valid := []struct {
		goos, goarch, variant string
		want                  Platform
	}{
		{"linux", "amd64", "", linuxAMD64()},
		{"linux", "amd64", "v1", linuxAMD64()},
		{"linux", "arm64", "", linuxARM64()},
		{"linux", "arm64", "v8", linuxARM64()},
	}
	for _, testCase := range valid {
		got, ok := CanonicalPlatform(testCase.goos, testCase.goarch, testCase.variant)
		if !ok || got != testCase.want {
			t.Fatalf("CanonicalPlatform(%s/%s/%s) = %+v, %v", testCase.goos, testCase.goarch, testCase.variant, got, ok)
		}
	}
	invalid := [][3]string{
		{"linux", "amd64", "v8"},
		{"linux", "arm64", "v9"},
		{"linux", "arm", "v7"},
		{"windows", "amd64", ""},
		{"darwin", "arm64", ""},
	}
	for _, testCase := range invalid {
		if got, ok := CanonicalPlatform(testCase[0], testCase[1], testCase[2]); ok {
			t.Fatalf("CanonicalPlatform(%v) = %+v, want refused", testCase, got)
		}
	}
}

func TestDerivePlatforms__readsSingleImageConfigAndValidatesDigest(t *testing.T) {
	repo := newMemoryRepository()
	manifestDigest := addImageManifest(repo, "linux", "amd64", "v1")
	_, raw, err := repo.ReadManifest(manifestDigest)
	if err != nil {
		t.Fatalf("read fixture manifest: %v", err)
	}
	images, err := DerivePlatforms(manifestDigest, OCIManifestMediaType, raw, repo)
	if err != nil {
		t.Fatalf("DerivePlatforms: %v", err)
	}
	if len(images) != 1 || images[0].Platform != linuxAMD64() || images[0].ManifestDigest != manifestDigest {
		t.Fatalf("images = %+v", images)
	}
	// Media type may be inferred when the caller did not carry it.
	inferred, err := DerivePlatforms(manifestDigest, "", raw, repo)
	if err != nil || len(inferred) != 1 || inferred[0].Platform != linuxAMD64() {
		t.Fatalf("inferred platforms = %+v, %v", inferred, err)
	}
	if _, err := DerivePlatforms(digestFilled("f"), OCIManifestMediaType, raw, repo); err == nil {
		t.Fatal("manifest digest mismatch accepted")
	}
	if _, err := DerivePlatforms(manifestDigest, "application/json", raw, repo); err == nil {
		t.Fatal("unknown media type accepted")
	}
	// Docker v2 manifests carry the same config descriptor.
	if _, err := DerivePlatforms(manifestDigest, DockerManifestMediaType, raw, repo); err != nil {
		t.Fatalf("Docker manifest media type refused: %v", err)
	}
}

func TestDerivePlatforms__readsIndexAndIgnoresAttestationDescriptor(t *testing.T) {
	repo := newMemoryRepository()
	indexDigest := addImageIndex(repo, []indexChild{
		{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}},
		{Platform: descriptorPlatform{OS: "linux", Architecture: "arm64", Variant: "v8"}},
	}, true)
	mediaType, raw, err := repo.ReadManifest(indexDigest)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	images, err := DerivePlatforms(indexDigest, mediaType, raw, repo)
	if err != nil {
		t.Fatalf("DerivePlatforms index: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("platforms = %+v", images)
	}
	if images[0].Platform != linuxAMD64() || images[1].Platform != linuxARM64() {
		t.Fatalf("platform order = %+v", images)
	}
	if images[0].ManifestDigest == indexDigest || images[1].ManifestDigest == indexDigest {
		t.Fatal("index platform manifest digest should be the child manifest, not the index")
	}
	// Docker manifest list carries the same structure.
	if _, err := DerivePlatforms(indexDigest, DockerListMediaType, raw, repo); err != nil {
		t.Fatalf("Docker manifest list refused: %v", err)
	}
}

func storeRawManifest(t *testing.T, repo *memoryRepository, mediaType string, object map[string]any) (string, []byte) {
	t.Helper()
	raw := marshalDocument(t, object)
	return repo.addManifest(mediaType, raw), raw
}

func TestDerivePlatforms__refusesUnsupportedOrInconsistentIndexLayouts(t *testing.T) {
	cases := []struct {
		name  string
		build func(t *testing.T, repo *memoryRepository) (string, string, []byte)
		want  string
	}{
		{
			name: "third platform arm v7",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{
					{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}},
					{Platform: descriptorPlatform{OS: "linux", Architecture: "arm64"}},
					{Platform: descriptorPlatform{OS: "linux", Architecture: "arm", Variant: "v7"}},
				}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "not supported",
		},
		{
			name: "arm64 variant v9",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{
					{Platform: descriptorPlatform{OS: "linux", Architecture: "arm64", Variant: "v9"}},
				}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "not supported",
		},
		{
			name: "duplicate platform",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{
					{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}},
					{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64", Variant: "v1"}},
				}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "more than once",
		},
		{
			name: "nested index descriptor",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{
					{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}, MediaType: OCIIndexMediaType},
				}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "nested index",
		},
		{
			name: "non-manifest media type",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{
					{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}, MediaType: "application/json"},
				}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "not an image manifest",
		},
		{
			name: "config disagrees with descriptor platform",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{{
					Platform:   descriptorPlatform{OS: "linux", Architecture: "amd64"},
					ConfigOS:   "linux",
					ConfigArch: "arm64",
				}}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "disagrees with config",
		},
		{
			name: "config variant unsupported",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest := addImageIndex(repo, []indexChild{{
					Platform:      descriptorPlatform{OS: "linux", Architecture: "arm64"},
					ConfigVariant: "v9",
				}}, false)
				_, raw, _ := repo.ReadManifest(digest)
				return digest, OCIIndexMediaType, raw
			},
			want: "variant",
		},
		{
			name: "attestation annotation on a real platform",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				childDigest := addImageManifest(repo, "linux", "amd64", "")
				_, childRaw, _ := repo.ReadManifest(childDigest)
				indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIIndexMediaType,
					"manifests": []any{map[string]any{
						"mediaType": OCIManifestMediaType,
						"digest":    childDigest,
						"size":      len(childRaw),
						"platform":  map[string]any{"os": "linux", "architecture": "amd64"},
						"annotations": map[string]any{
							AttestationAnnotation: AttestationManifest,
						},
					}},
				})
				return indexDigest, OCIIndexMediaType, raw
			},
			want: "not an unknown/unknown platform",
		},
		{
			name: "unknown platform without annotation",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIIndexMediaType,
					"manifests": []any{map[string]any{
						"mediaType": OCIManifestMediaType,
						"digest":    digestFilled("f"),
						"size":      int64(2),
						"platform":  map[string]any{"os": "unknown", "architecture": "unknown"},
					}},
				})
				return indexDigest, OCIIndexMediaType, raw
			},
			want: "not supported",
		},
		{
			name: "descriptor without platform",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				childDigest := addImageManifest(repo, "linux", "amd64", "")
				_, childRaw, _ := repo.ReadManifest(childDigest)
				indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIIndexMediaType,
					"manifests": []any{map[string]any{
						"mediaType": OCIManifestMediaType,
						"digest":    childDigest,
						"size":      len(childRaw),
					}},
				})
				return indexDigest, OCIIndexMediaType, raw
			},
			want: "no platform",
		},
		{
			name: "index carries config",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIIndexMediaType,
					"config":        map[string]any{"mediaType": OCIConfigMediaType, "digest": digestFilled("a"), "size": int64(2)},
					"manifests":     []any{},
				})
				return indexDigest, OCIIndexMediaType, raw
			},
			want: "config descriptor",
		},
		{
			name: "empty index",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIIndexMediaType,
					"manifests":     []any{},
				})
				return indexDigest, OCIIndexMediaType, raw
			},
			want: "covers no supported platform",
		},
		{
			name: "manifest is a nested index",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest, raw := storeRawManifest(t, repo, OCIManifestMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIManifestMediaType,
					"manifests":     []any{},
				})
				return digest, OCIManifestMediaType, raw
			},
			want: "nested an index",
		},
		{
			name: "manifest without config",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest, raw := storeRawManifest(t, repo, OCIManifestMediaType, map[string]any{
					"schemaVersion": 2,
					"mediaType":     OCIManifestMediaType,
					"layers":        []any{},
				})
				return digest, OCIManifestMediaType, raw
			},
			want: "no config descriptor",
		},
		{
			name: "schemaVersion one",
			build: func(t *testing.T, repo *memoryRepository) (string, string, []byte) {
				digest, raw := storeRawManifest(t, repo, OCIManifestMediaType, map[string]any{
					"schemaVersion": 1,
					"mediaType":     OCIManifestMediaType,
					"config":        map[string]any{"mediaType": OCIConfigMediaType, "digest": digestFilled("a"), "size": int64(2)},
					"layers":        []any{},
				})
				return digest, OCIManifestMediaType, raw
			},
			want: "schemaVersion",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repo := newMemoryRepository()
			digest, mediaType, raw := testCase.build(t, repo)
			if _, err := DerivePlatforms(digest, mediaType, raw, repo); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("DerivePlatforms error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestDerivePlatforms__refusesChildDigestAndConfigMismatches(t *testing.T) {
	repo := newMemoryRepository()
	childRaw := marshalDocument(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIManifestMediaType,
		"config":        map[string]any{"mediaType": OCIConfigMediaType, "digest": digestFilled("a"), "size": int64(2)},
		"layers":        []any{},
	})
	// Store the child under a digest that is not its content digest.
	repo.manifests[digestFilled("f")] = storedManifest{mediaType: OCIManifestMediaType, raw: childRaw}
	indexDigest, raw := storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIIndexMediaType,
		"manifests": []any{map[string]any{
			"mediaType": OCIManifestMediaType,
			"digest":    digestFilled("f"),
			"size":      len(childRaw),
			"platform":  map[string]any{"os": "linux", "architecture": "amd64"},
		}},
	})
	if _, err := DerivePlatforms(indexDigest, OCIIndexMediaType, raw, repo); err == nil || !strings.Contains(err.Error(), "content digest") {
		t.Fatalf("child digest mismatch error = %v", err)
	}

	repo = newMemoryRepository()
	childDigest := addImageManifest(repo, "linux", "amd64", "")
	_, childRaw, err := repo.ReadManifest(childDigest)
	if err != nil {
		t.Fatalf("read child: %v", err)
	}
	indexDigest, raw = storeRawManifest(t, repo, OCIIndexMediaType, map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIIndexMediaType,
		"manifests": []any{map[string]any{
			"mediaType": OCIManifestMediaType,
			"digest":    childDigest,
			"size":      len(childRaw) + 1,
			"platform":  map[string]any{"os": "linux", "architecture": "amd64"},
		}},
	})
	if _, err := DerivePlatforms(indexDigest, OCIIndexMediaType, raw, repo); err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("child length mismatch error = %v", err)
	}
}

func TestReadControlPlanePlatforms__requiresDigestPinnedReference(t *testing.T) {
	repo := newMemoryRepository()
	manifestDigest := addImageManifest(repo, "linux", "arm64", "v8")
	reference := "ghcr.io/tsic404/kos-control-plane@" + manifestDigest
	images, err := ReadControlPlanePlatforms(reference, repo)
	if err != nil {
		t.Fatalf("ReadControlPlanePlatforms: %v", err)
	}
	if len(images) != 1 || images[0].Platform != linuxARM64() {
		t.Fatalf("images = %+v", images)
	}
	if _, err := ReadControlPlanePlatforms("ghcr.io/tsic404/kos-control-plane:v0.1.0", repo); err == nil {
		t.Fatal("tag-pinned reference accepted")
	}
	if _, err := ReadControlPlanePlatforms("ghcr.io/tsic404/kos-control-plane@"+digestFilled("e"), repo); err == nil {
		t.Fatal("missing manifest accepted")
	}
}

func TestEqualPlatformsAndPlatformImagesFor__compareSets(t *testing.T) {
	left := []Platform{linuxARM64(), linuxAMD64()}
	right := []Platform{linuxAMD64(), linuxARM64()}
	if !EqualPlatforms(left, right) {
		t.Fatal("equal platform sets reported unequal")
	}
	if EqualPlatforms(left, []Platform{linuxAMD64()}) {
		t.Fatal("different platform sizes reported equal")
	}
	if EqualPlatforms(left, []Platform{linuxAMD64(), {GOOS: "linux", GOARCH: "arm"}}) {
		t.Fatal("different platform members reported equal")
	}
	images := []PlatformImage{{Platform: linuxAMD64(), ManifestDigest: digestFilled("a")}, {Platform: linuxARM64(), ManifestDigest: digestFilled("b")}}
	platforms := PlatformImagesFor(images)
	if len(platforms) != 2 || platforms[0] != linuxAMD64() || platforms[1] != linuxARM64() {
		t.Fatalf("PlatformImagesFor = %v", platforms)
	}
}
