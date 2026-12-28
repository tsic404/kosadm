package releasepair

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// The pair artifact format is fixed by ADM-C-74: one OCI image manifest in
// ghcr.io/tsic404/kosadm, an empty OCI config and bare blob layers (no tar, no
// compression), one of which is release-pair.json.
const (
	PairRepository = "ghcr.io/tsic404/kosadm"
	// ControlPlaneRepository is the only repository an official pair may name.
	ControlPlaneRepository = "ghcr.io/tsic404/kos-control-plane"
	PairManifestMedia      = OCIManifestMediaType
	PairArtifactType       = "application/vnd.kos.release-pair.v1"
	EmptyConfigMediaType   = "application/vnd.oci.empty.v1+json"
	EmptyConfigBytes       = "{}"
	EmptyConfigDigest      = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	PairLayerMediaType     = "application/json"
	PairLayerName          = "release-pair.json"
	CLILayerMediaType      = "application/octet-stream"
	TitleAnnotation        = "org.opencontainers.image.title"
)

type descriptorPlatform struct {
	OS           string
	Architecture string
	Variant      string
}

// descriptor is one OCI content descriptor in a manifest or index.
type descriptor struct {
	MediaType   string
	Digest      string
	Size        int64
	Title       string
	Platform    *descriptorPlatform
	Annotations map[string]string
}

// parseRegistryDescriptor reads an OCI descriptor from an image manifest or
// index, refusing external URLs, unknown members and malformed digests.
func parseRegistryDescriptor(value any, allowPlatform bool) (descriptor, error) {
	object, err := requireObject(value)
	if err != nil {
		return descriptor{}, err
	}
	optional := []string{"annotations"}
	if allowPlatform {
		optional = append(optional, "platform")
	}
	if err := requireFields(object, []string{"mediaType", "digest", "size"}, optional); err != nil {
		return descriptor{}, err
	}
	mediaType, err := requireString(object, "mediaType")
	if err != nil {
		return descriptor{}, err
	}
	digest, err := requireString(object, "digest")
	if err != nil {
		return descriptor{}, err
	}
	if !isDigestText(digest) {
		return descriptor{}, fmt.Errorf("descriptor digest %q is not sha256:<64 lowercase hex>", digest)
	}
	size, err := requireSize(object, "size")
	if err != nil {
		return descriptor{}, err
	}
	annotations := map[string]string{}
	if rawAnnotations, found := object["annotations"]; found {
		annotations, err = parseStringMap(rawAnnotations)
		if err != nil {
			return descriptor{}, fmt.Errorf("descriptor annotations: %w", err)
		}
	}
	parsed := descriptor{MediaType: mediaType, Digest: digest, Size: size, Annotations: annotations}
	if rawPlatform, found := object["platform"]; found {
		platformObject, err := requireObject(rawPlatform)
		if err != nil {
			return descriptor{}, fmt.Errorf("descriptor platform: %w", err)
		}
		if err := requireFields(platformObject, []string{"os", "architecture"}, []string{"variant"}); err != nil {
			return descriptor{}, fmt.Errorf("descriptor platform: %w", err)
		}
		osName, err := requireString(platformObject, "os")
		if err != nil {
			return descriptor{}, fmt.Errorf("descriptor platform: %w", err)
		}
		architecture, err := requireString(platformObject, "architecture")
		if err != nil {
			return descriptor{}, fmt.Errorf("descriptor platform: %w", err)
		}
		variant, err := optionalString(platformObject, "variant")
		if err != nil {
			return descriptor{}, fmt.Errorf("descriptor platform: %w", err)
		}
		parsed.Platform = &descriptorPlatform{OS: osName, Architecture: architecture, Variant: variant}
	}
	return parsed, nil
}

func optionalString(object map[string]any, member string) (string, error) {
	value, found := object[member]
	if !found || value == nil {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("member %q is not a string", member)
	}
	return text, nil
}

func requireSize(object map[string]any, member string) (int64, error) {
	number, ok := object[member].(json.Number)
	if !ok {
		return 0, fmt.Errorf("member %q is not an integer", member)
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return 0, fmt.Errorf("member %q is not an integer", member)
	}
	value, err := json.Number(text).Int64()
	if err != nil || value < 0 {
		return 0, fmt.Errorf("member %q is not a non-negative integer", member)
	}
	return value, nil
}

func parseStringMap(value any) (map[string]string, error) {
	object, err := requireObject(value)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(object))
	for key, raw := range object {
		text, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("annotation %q is not a string", key)
		}
		result[key] = text
	}
	return result, nil
}

type manifestDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type manifestDocument struct {
	SchemaVersion int                  `json:"schemaVersion"`
	MediaType     string               `json:"mediaType"`
	ArtifactType  string               `json:"artifactType"`
	Config        manifestDescriptor   `json:"config"`
	Layers        []manifestDescriptor `json:"layers"`
}

// BuildPairManifest builds the single fixed OCI manifest for one pair. The
// caller still has to push the returned blobs and this manifest to the pair
// repository and read the complete artifact back.
func BuildPairManifest(pairBytes []byte, clis map[string][]byte) ([]byte, error) {
	pair, err := ParsePair(pairBytes)
	if err != nil {
		return nil, err
	}
	if len(clis) != len(pair.CLI) {
		return nil, fmt.Errorf("pair declares %d CLI assets but %d were supplied", len(pair.CLI), len(clis))
	}
	layers := []manifestDescriptor{{
		MediaType:   PairLayerMediaType,
		Digest:      sha256Digest(pairBytes),
		Size:        int64(len(pairBytes)),
		Annotations: map[string]string{TitleAnnotation: PairLayerName},
	}}
	entries := append([]CLIEntry(nil), pair.CLI...)
	sort.Slice(entries, func(left, right int) bool { return entries[left].Asset < entries[right].Asset })
	for _, entry := range entries {
		blob, found := clis[entry.Asset]
		if !found {
			return nil, fmt.Errorf("pair asset %q has no CLI bytes", entry.Asset)
		}
		if sha256Hex(blob) != entry.SHA256 {
			return nil, fmt.Errorf("pair asset %q bytes do not match its declared sha256", entry.Asset)
		}
		layers = append(layers, manifestDescriptor{
			MediaType:   CLILayerMediaType,
			Digest:      "sha256:" + entry.SHA256,
			Size:        int64(len(blob)),
			Annotations: map[string]string{TitleAnnotation: entry.Asset},
		})
	}
	document := manifestDocument{
		SchemaVersion: 2,
		MediaType:     PairManifestMedia,
		ArtifactType:  PairArtifactType,
		Config: manifestDescriptor{
			MediaType: EmptyConfigMediaType,
			Digest:    EmptyConfigDigest,
			Size:      int64(len(EmptyConfigBytes)),
		},
		Layers: layers,
	}
	return json.Marshal(document)
}

// pairManifest is the parsed pair artifact manifest.
type pairManifest struct {
	MediaType    string
	ArtifactType string
	Config       descriptor
	Layers       []descriptor
}

// ParsePairManifest decodes the pair artifact manifest strictly: one artifact
// type, an empty config, bare layers with unique titles and no other fields.
func ParsePairManifest(raw []byte) (pairManifest, error) {
	document, err := decodeDocument(raw)
	if err != nil {
		return pairManifest{}, fmt.Errorf("pair manifest: %w", err)
	}
	object, err := requireObject(document)
	if err != nil {
		return pairManifest{}, fmt.Errorf("pair manifest: %w", err)
	}
	for _, member := range []string{"schemaVersion", "artifactType", "config", "layers"} {
		if _, found := object[member]; !found {
			return pairManifest{}, fmt.Errorf("pair manifest: missing member %q", member)
		}
	}
	for member := range object {
		switch member {
		case "schemaVersion", "mediaType", "artifactType", "config", "layers", "annotations":
		default:
			return pairManifest{}, fmt.Errorf("pair manifest: unexpected member %q", member)
		}
	}
	if rawAnnotations, found := object["annotations"]; found {
		if _, err := parseStringMap(rawAnnotations); err != nil {
			return pairManifest{}, fmt.Errorf("pair manifest annotations: %w", err)
		}
	}
	if err := requireSchemaVersionTwo(object); err != nil {
		return pairManifest{}, fmt.Errorf("pair manifest: %w", err)
	}
	mediaType := PairManifestMedia
	if rawMediaType, found := object["mediaType"]; found {
		text, ok := rawMediaType.(string)
		if !ok || text != PairManifestMedia {
			return pairManifest{}, fmt.Errorf("pair manifest: mediaType %v is not %s", rawMediaType, PairManifestMedia)
		}
	}
	artifactType, err := requireString(object, "artifactType")
	if err != nil {
		return pairManifest{}, fmt.Errorf("pair manifest: %w", err)
	}
	if artifactType != PairArtifactType {
		return pairManifest{}, fmt.Errorf("pair manifest: artifactType %q is not %s", artifactType, PairArtifactType)
	}
	config, err := parsePairDescriptor(object["config"], false)
	if err != nil {
		return pairManifest{}, fmt.Errorf("pair manifest config: %w", err)
	}
	if config.MediaType != EmptyConfigMediaType || config.Digest != EmptyConfigDigest || config.Size != int64(len(EmptyConfigBytes)) {
		return pairManifest{}, errors.New("pair manifest config is not the empty OCI config {}")
	}
	rawLayers, ok := object["layers"].([]any)
	if !ok || len(rawLayers) == 0 {
		return pairManifest{}, errors.New("pair manifest carries no layers")
	}
	layers := make([]descriptor, 0, len(rawLayers))
	seenTitles := map[string]bool{}
	for _, rawLayer := range rawLayers {
		layer, err := parsePairDescriptor(rawLayer, true)
		if err != nil {
			return pairManifest{}, fmt.Errorf("pair manifest layer: %w", err)
		}
		if layer.Size == 0 {
			return pairManifest{}, fmt.Errorf("pair manifest layer %q is empty", layer.Title)
		}
		if seenTitles[layer.Title] {
			return pairManifest{}, fmt.Errorf("pair manifest layer title %q appears more than once", layer.Title)
		}
		seenTitles[layer.Title] = true
		layers = append(layers, layer)
	}
	return pairManifest{MediaType: mediaType, ArtifactType: artifactType, Config: config, Layers: layers}, nil
}

func parsePairDescriptor(value any, withTitle bool) (descriptor, error) {
	object, err := requireObject(value)
	if err != nil {
		return descriptor{}, err
	}
	if err := requireFields(object, []string{"mediaType", "digest", "size"}, []string{"annotations"}); err != nil {
		return descriptor{}, err
	}
	mediaType, err := requireString(object, "mediaType")
	if err != nil {
		return descriptor{}, err
	}
	digest, err := requireString(object, "digest")
	if err != nil {
		return descriptor{}, err
	}
	if !isDigestText(digest) {
		return descriptor{}, fmt.Errorf("digest %q is not sha256:<64 lowercase hex>", digest)
	}
	size, err := requireSize(object, "size")
	if err != nil {
		return descriptor{}, err
	}
	annotations := map[string]string{}
	if rawAnnotations, found := object["annotations"]; found {
		annotations, err = parseStringMap(rawAnnotations)
		if err != nil {
			return descriptor{}, fmt.Errorf("annotations: %w", err)
		}
		if err := requireExactMembers(annotationsAny(annotations), TitleAnnotation); err != nil {
			return descriptor{}, fmt.Errorf("annotations: %w", err)
		}
	}
	title := annotations[TitleAnnotation]
	if withTitle {
		if title == "" {
			return descriptor{}, errors.New("layer carries no org.opencontainers.image.title annotation")
		}
	} else if title != "" {
		return descriptor{}, errors.New("config descriptor must not carry a title annotation")
	}
	return descriptor{MediaType: mediaType, Digest: digest, Size: size, Title: title, Annotations: annotations}, nil
}

func annotationsAny(annotations map[string]string) map[string]any {
	object := make(map[string]any, len(annotations))
	for key, value := range annotations {
		object[key] = value
	}
	return object
}

// VerifiedPair is a pair artifact whose manifest, config and every layer were
// read back from the fixed repository and matched against their digests.
type VerifiedPair struct {
	Pair           Pair
	PairBytes      []byte
	ManifestBytes  []byte
	ManifestDigest string
	CLIs           map[string][]byte
}

// VerifyPairArtifact reads and verifies the complete pair artifact at the fixed
// manifest digest (ADM-C-74). Missing, extra or mismatched layers refuse the
// whole pair rather than yielding a usable subset.
func VerifyPairArtifact(manifestDigest string, manifestBytes []byte, repo ContentRepository) (*VerifiedPair, error) {
	if err := verifyContentDigest(manifestDigest, manifestBytes); err != nil {
		return nil, fmt.Errorf("pair manifest: %w", err)
	}
	manifest, err := ParsePairManifest(manifestBytes)
	if err != nil {
		return nil, err
	}
	config, err := repo.ReadBlob(manifest.Config.Digest)
	if err != nil {
		return nil, fmt.Errorf("read pair config %s: %w", manifest.Config.Digest, err)
	}
	if string(config) != EmptyConfigBytes {
		return nil, fmt.Errorf("pair config bytes are %q, want %q", string(config), EmptyConfigBytes)
	}
	if err := verifyContentDigest(manifest.Config.Digest, config); err != nil {
		return nil, fmt.Errorf("pair config: %w", err)
	}
	var pairBytes []byte
	cliBlobs := map[string][]byte{}
	layerDigests := map[string]string{}
	for _, layer := range manifest.Layers {
		blob, err := repo.ReadBlob(layer.Digest)
		if err != nil {
			return nil, fmt.Errorf("read pair layer %s: %w", layer.Digest, err)
		}
		if int64(len(blob)) != layer.Size {
			return nil, fmt.Errorf("pair layer %q length %d disagrees with descriptor size %d", layer.Title, len(blob), layer.Size)
		}
		if err := verifyContentDigest(layer.Digest, blob); err != nil {
			return nil, fmt.Errorf("pair layer %q: %w", layer.Title, err)
		}
		if layer.Title == PairLayerName {
			if layer.MediaType != PairLayerMediaType {
				return nil, fmt.Errorf("pair manifest layer %q media type %q is not %s", PairLayerName, layer.MediaType, PairLayerMediaType)
			}
			if pairBytes != nil {
				return nil, fmt.Errorf("pair manifest carries %q more than once", PairLayerName)
			}
			pairBytes = blob
			continue
		}
		if layer.MediaType != CLILayerMediaType {
			return nil, fmt.Errorf("CLI layer %q media type %q is not %s", layer.Title, layer.MediaType, CLILayerMediaType)
		}
		if _, duplicate := cliBlobs[layer.Title]; duplicate {
			return nil, fmt.Errorf("CLI layer %q appears more than once", layer.Title)
		}
		cliBlobs[layer.Title] = blob
		layerDigests[layer.Title] = layer.Digest
	}
	if pairBytes == nil {
		return nil, fmt.Errorf("pair manifest carries no %q layer", PairLayerName)
	}
	pair, err := ParsePair(pairBytes)
	if err != nil {
		return nil, err
	}
	if len(cliBlobs) != len(pair.CLI) {
		return nil, fmt.Errorf("pair manifest carries %d CLI layers but release-pair.json declares %d", len(cliBlobs), len(pair.CLI))
	}
	for _, entry := range pair.CLI {
		blob, found := cliBlobs[entry.Asset]
		if !found {
			return nil, fmt.Errorf("pair manifest carries no layer for asset %q", entry.Asset)
		}
		if sha256Hex(blob) != entry.SHA256 {
			return nil, fmt.Errorf("pair layer %q bytes do not match release-pair.json sha256", entry.Asset)
		}
		if layerDigests[entry.Asset] != "sha256:"+entry.SHA256 {
			return nil, fmt.Errorf("pair layer %q descriptor digest disagrees with release-pair.json sha256", entry.Asset)
		}
	}
	return &VerifiedPair{
		Pair:           pair,
		PairBytes:      pairBytes,
		ManifestBytes:  manifestBytes,
		ManifestDigest: manifestDigest,
		CLIs:           cliBlobs,
	}, nil
}
