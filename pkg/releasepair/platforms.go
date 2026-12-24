package releasepair

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Media types the pair and control-plane checks understand. The control-plane
// image may be an OCI image manifest or index, or the Docker v2 equivalents;
// anything else is refused rather than guessed.
const (
	OCIManifestMediaType    = "application/vnd.oci.image.manifest.v1+json"
	DockerManifestMediaType = "application/vnd.docker.distribution.manifest.v2+json"
	OCIIndexMediaType       = "application/vnd.oci.image.index.v1+json"
	DockerListMediaType     = "application/vnd.docker.distribution.manifest.list.v2+json"
	OCIConfigMediaType      = "application/vnd.oci.image.config.v1+json"
	DockerConfigMediaType   = "application/vnd.docker.container.image.v1+json"

	AttestationAnnotation = "vnd.docker.reference.type"
	AttestationManifest   = "attestation-manifest"
)

// Platform is one release pair v1 platform, mapped verbatim to GOOS/GOARCH.
type Platform struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
}

// PlatformImage pairs a platform with the digest carrying its image config:
// the top-level digest for a single manifest, the child manifest digest for an
// index.
type PlatformImage struct {
	Platform       Platform
	ManifestDigest string
}

// CanonicalPlatform maps an image os/architecture/variant to the release pair
// v1 platform set. Other platforms and variants are refused, not ignored.
func CanonicalPlatform(goos, goarch, variant string) (Platform, bool) {
	if goos != "linux" {
		return Platform{}, false
	}
	switch goarch {
	case "amd64":
		if variant == "" || variant == "v1" {
			return Platform{GOOS: "linux", GOARCH: "amd64"}, true
		}
	case "arm64":
		if variant == "" || variant == "v8" {
			return Platform{GOOS: "linux", GOARCH: "arm64"}, true
		}
	}
	return Platform{}, false
}

func sortPlatforms(platforms []Platform) {
	sort.Slice(platforms, func(left, right int) bool {
		if platforms[left].GOOS != platforms[right].GOOS {
			return platforms[left].GOOS < platforms[right].GOOS
		}
		return platforms[left].GOARCH < platforms[right].GOARCH
	})
}

func sortPlatformImages(images []PlatformImage) {
	sort.Slice(images, func(left, right int) bool {
		if images[left].Platform.GOOS != images[right].Platform.GOOS {
			return images[left].Platform.GOOS < images[right].Platform.GOOS
		}
		return images[left].Platform.GOARCH < images[right].Platform.GOARCH
	})
}

// ContentRepository reads digest-addressed content from one fixed repository:
// manifests by reference and blobs by digest.
type ContentRepository interface {
	ReadManifest(reference string) (mediaType string, raw []byte, err error)
	ReadBlob(digest string) ([]byte, error)
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func verifyContentDigest(digest string, data []byte) error {
	if !isDigestText(digest) {
		return fmt.Errorf("digest %q is not sha256:<64 lowercase hex>", digest)
	}
	if got := sha256Digest(data); got != digest {
		return fmt.Errorf("content digest is %s, want %s", got, digest)
	}
	return nil
}

// ReadControlPlanePlatforms reads the fixed control-plane image manifest by
// digest and returns the platform set it actually covers (ADM-C-74).
func ReadControlPlanePlatforms(reference string, repo ContentRepository) ([]PlatformImage, error) {
	digest, err := ControlPlaneDigest(reference)
	if err != nil {
		return nil, err
	}
	mediaType, raw, err := repo.ReadManifest(digest)
	if err != nil {
		return nil, fmt.Errorf("read control-plane manifest %s: %w", digest, err)
	}
	return DerivePlatforms(digest, mediaType, raw, repo)
}

// DerivePlatforms reads the verified manifests and configs of one fixed image
// and returns the platforms it covers. Single image manifests derive their
// platform from the config; indexes take each direct child descriptor's
// platform, read the child manifest and config back and verify they agree.
func DerivePlatforms(manifestDigest, mediaType string, raw []byte, repo ContentRepository) ([]PlatformImage, error) {
	if err := verifyContentDigest(manifestDigest, raw); err != nil {
		return nil, fmt.Errorf("control-plane manifest: %w", err)
	}
	document, err := decodeDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("control-plane manifest: %w", err)
	}
	object, err := requireObject(document)
	if err != nil {
		return nil, fmt.Errorf("control-plane manifest: %w", err)
	}
	if mediaType == "" {
		mediaType = inferManifestMediaType(object)
	}
	switch mediaType {
	case OCIManifestMediaType, DockerManifestMediaType:
		image, err := singleImagePlatform(manifestDigest, object, repo)
		if err != nil {
			return nil, err
		}
		return []PlatformImage{image}, nil
	case OCIIndexMediaType, DockerListMediaType:
		return indexPlatforms(object, repo)
	default:
		return nil, fmt.Errorf("control-plane manifest media type %q is not an image manifest or index", mediaType)
	}
}

func inferManifestMediaType(object map[string]any) string {
	if _, hasManifests := object["manifests"]; hasManifests {
		return OCIIndexMediaType
	}
	if _, hasConfig := object["config"]; hasConfig {
		return OCIManifestMediaType
	}
	return ""
}

func singleImagePlatform(manifestDigest string, manifest map[string]any, repo ContentRepository) (PlatformImage, error) {
	if _, hasManifests := manifest["manifests"]; hasManifests {
		return PlatformImage{}, errors.New("control-plane child manifest is nested an index")
	}
	if err := requireSchemaVersionTwo(manifest); err != nil {
		return PlatformImage{}, fmt.Errorf("control-plane manifest: %w", err)
	}
	configValue, found := manifest["config"]
	if !found {
		return PlatformImage{}, errors.New("control-plane manifest carries no config descriptor")
	}
	configDescriptor, err := parseRegistryDescriptor(configValue, false)
	if err != nil {
		return PlatformImage{}, fmt.Errorf("control-plane config descriptor: %w", err)
	}
	struct_ := configImageStruct{}
	if err := readImageConfig(configDescriptor, repo, &struct_); err != nil {
		return PlatformImage{}, err
	}
	platform, supported := CanonicalPlatform(struct_.OS, struct_.Architecture, struct_.Variant)
	if !supported {
		return PlatformImage{}, fmt.Errorf("control-plane image platform %s/%s variant %q is not supported by release pair v1", struct_.OS, struct_.Architecture, struct_.Variant)
	}
	return PlatformImage{Platform: platform, ManifestDigest: manifestDigest}, nil
}

func indexPlatforms(index map[string]any, repo ContentRepository) ([]PlatformImage, error) {
	if err := requireSchemaVersionTwo(index); err != nil {
		return nil, fmt.Errorf("control-plane index: %w", err)
	}
	if _, hasConfig := index["config"]; hasConfig {
		return nil, errors.New("control-plane index carries a config descriptor")
	}
	rawDescriptors, ok := index["manifests"].([]any)
	if !ok {
		return nil, errors.New("control-plane index carries no manifests array")
	}
	images := make([]PlatformImage, 0, len(rawDescriptors))
	seen := map[Platform]bool{}
	for _, rawDescriptor := range rawDescriptors {
		descriptor, err := parseRegistryDescriptor(rawDescriptor, true)
		if err != nil {
			return nil, fmt.Errorf("control-plane index descriptor: %w", err)
		}
		if isAttestationDescriptor(descriptor) {
			continue
		}
		if descriptor.Annotations[AttestationAnnotation] == AttestationManifest {
			return nil, fmt.Errorf("control-plane index descriptor %s is marked %s but is not an unknown/unknown platform", descriptor.Digest, AttestationManifest)
		}
		if descriptor.Platform == nil {
			return nil, errors.New("control-plane index descriptor carries no platform")
		}
		platform, supported := CanonicalPlatform(descriptor.Platform.OS, descriptor.Platform.Architecture, descriptor.Platform.Variant)
		if !supported {
			return nil, fmt.Errorf("control-plane index platform %s/%s variant %q is not supported by release pair v1", descriptor.Platform.OS, descriptor.Platform.Architecture, descriptor.Platform.Variant)
		}
		if seen[platform] {
			return nil, fmt.Errorf("control-plane index lists platform %s/%s more than once", platform.GOOS, platform.GOARCH)
		}
		seen[platform] = true
		switch descriptor.MediaType {
		case OCIManifestMediaType, DockerManifestMediaType:
		case OCIIndexMediaType, DockerListMediaType:
			return nil, fmt.Errorf("control-plane index descriptor %s is a nested index", descriptor.Digest)
		default:
			return nil, fmt.Errorf("control-plane index descriptor %s media type %q is not an image manifest", descriptor.Digest, descriptor.MediaType)
		}
		childMediaType, childRaw, err := repo.ReadManifest(descriptor.Digest)
		if err != nil {
			return nil, fmt.Errorf("read control-plane child manifest %s: %w", descriptor.Digest, err)
		}
		if childMediaType != "" && childMediaType != descriptor.MediaType {
			return nil, fmt.Errorf("control-plane child manifest %s media type %q disagrees with descriptor %q", descriptor.Digest, childMediaType, descriptor.MediaType)
		}
		if int64(len(childRaw)) != descriptor.Size {
			return nil, fmt.Errorf("control-plane child manifest %s length %d disagrees with descriptor size %d", descriptor.Digest, len(childRaw), descriptor.Size)
		}
		if err := verifyContentDigest(descriptor.Digest, childRaw); err != nil {
			return nil, fmt.Errorf("control-plane child manifest: %w", err)
		}
		childDocument, err := decodeDocument(childRaw)
		if err != nil {
			return nil, fmt.Errorf("control-plane child manifest %s: %w", descriptor.Digest, err)
		}
		childObject, err := requireObject(childDocument)
		if err != nil {
			return nil, fmt.Errorf("control-plane child manifest %s: %w", descriptor.Digest, err)
		}
		if err := requireSchemaVersionTwo(childObject); err != nil {
			return nil, fmt.Errorf("control-plane child manifest %s: %w", descriptor.Digest, err)
		}
		if _, hasManifests := childObject["manifests"]; hasManifests {
			return nil, fmt.Errorf("control-plane child manifest %s is a nested index", descriptor.Digest)
		}
		configValue, found := childObject["config"]
		if !found {
			return nil, fmt.Errorf("control-plane child manifest %s carries no config descriptor", descriptor.Digest)
		}
		configDescriptor, err := parseRegistryDescriptor(configValue, false)
		if err != nil {
			return nil, fmt.Errorf("control-plane child config descriptor: %w", err)
		}
		config := configImageStruct{}
		if err := readImageConfig(configDescriptor, repo, &config); err != nil {
			return nil, err
		}
		if config.OS != descriptor.Platform.OS || config.Architecture != descriptor.Platform.Architecture {
			return nil, fmt.Errorf("control-plane child manifest %s descriptor platform %s/%s disagrees with config %s/%s", descriptor.Digest, descriptor.Platform.OS, descriptor.Platform.Architecture, config.OS, config.Architecture)
		}
		if config.Variant != "" {
			if _, supported := CanonicalPlatform(config.OS, config.Architecture, config.Variant); !supported {
				return nil, fmt.Errorf("control-plane child manifest %s config variant %q is not supported by release pair v1", descriptor.Digest, config.Variant)
			}
		}
		images = append(images, PlatformImage{Platform: platform, ManifestDigest: descriptor.Digest})
	}
	if len(images) == 0 {
		return nil, errors.New("control-plane index covers no supported platform")
	}
	sortPlatformImages(images)
	return images, nil
}

type configImageStruct struct {
	OS           string
	Architecture string
	Variant      string
}

func readImageConfig(descriptor descriptor, repo ContentRepository, target *configImageStruct) error {
	if descriptor.MediaType != OCIConfigMediaType && descriptor.MediaType != DockerConfigMediaType {
		return fmt.Errorf("image config media type %q is not an image config", descriptor.MediaType)
	}
	if !isDigestText(descriptor.Digest) {
		return fmt.Errorf("image config digest %q is not sha256:<64 lowercase hex>", descriptor.Digest)
	}
	raw, err := repo.ReadBlob(descriptor.Digest)
	if err != nil {
		return fmt.Errorf("read image config %s: %w", descriptor.Digest, err)
	}
	if int64(len(raw)) != descriptor.Size {
		return fmt.Errorf("image config %s length %d disagrees with descriptor size %d", descriptor.Digest, len(raw), descriptor.Size)
	}
	if err := verifyContentDigest(descriptor.Digest, raw); err != nil {
		return fmt.Errorf("image config: %w", err)
	}
	document, err := decodeDocument(raw)
	if err != nil {
		return fmt.Errorf("image config %s: %w", descriptor.Digest, err)
	}
	object, err := requireObject(document)
	if err != nil {
		return fmt.Errorf("image config %s: %w", descriptor.Digest, err)
	}
	osName, err := requireString(object, "os")
	if err != nil {
		return fmt.Errorf("image config %s: %w", descriptor.Digest, err)
	}
	architecture, err := requireString(object, "architecture")
	if err != nil {
		return fmt.Errorf("image config %s: %w", descriptor.Digest, err)
	}
	variant := ""
	if rawVariant, found := object["variant"]; found && rawVariant != nil {
		text, ok := rawVariant.(string)
		if !ok {
			return fmt.Errorf("image config %s variant is not a string", descriptor.Digest)
		}
		variant = text
	}
	target.OS = osName
	target.Architecture = architecture
	target.Variant = variant
	return nil
}

func requireSchemaVersionTwo(object map[string]any) error {
	raw, found := object["schemaVersion"]
	if !found {
		return errors.New("schemaVersion is missing")
	}
	number, ok := raw.(json.Number)
	if !ok || number.String() != "2" {
		return fmt.Errorf("schemaVersion is %v, want 2", raw)
	}
	return nil
}

func isAttestationDescriptor(descriptor descriptor) bool {
	if descriptor.Annotations[AttestationAnnotation] != AttestationManifest {
		return false
	}
	return descriptor.Platform != nil && descriptor.Platform.OS == "unknown" && descriptor.Platform.Architecture == "unknown"
}

// EqualPlatforms reports whether two platform sets are identical, ignoring
// input order.
func EqualPlatforms(left, right []Platform) bool {
	if len(left) != len(right) {
		return false
	}
	leftCopy := append([]Platform(nil), left...)
	rightCopy := append([]Platform(nil), right...)
	sortPlatforms(leftCopy)
	sortPlatforms(rightCopy)
	for index := range leftCopy {
		if leftCopy[index] != rightCopy[index] {
			return false
		}
	}
	return true
}

// PlatformImagesFor returns the platform set of image entries.
func PlatformImagesFor(images []PlatformImage) []Platform {
	platforms := make([]Platform, 0, len(images))
	for _, image := range images {
		platforms = append(platforms, image.Platform)
	}
	sortPlatforms(platforms)
	return platforms
}

// AssetName names one platform's CLI asset with the release and GOOS/GOARCH.
func AssetName(releaseID string, platform Platform) string {
	return "kosadm-" + releaseID + "-" + platform.GOOS + "-" + platform.GOARCH
}
