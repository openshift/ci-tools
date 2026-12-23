package configresolver

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

const maxFollowDepth = 8

// namespace:name, matching the DPTP-5678 imagestream follow form.
var imagestreamFollowValue = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?:[a-z0-9]+(?:[._-][a-z0-9]+)*$`)

type followTarget struct {
	namespace string
	name      string
}

func isPrivateNamespace(ns string) bool {
	return strings.HasSuffix(ns, "-priv") || ns == "ocp-private"
}

// parseFollowValue interprets the /base annotation.
// Imagestream form is namespace:name. Values containing "/" are payload pullspecs
// (not implemented in this first cut — fail closed with a clear error).
func parseFollowValue(raw string) (*followTarget, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, nil
	}
	if strings.Contains(value, "/") {
		return nil, fmt.Errorf("payload follow targets are not supported yet")
	}
	if !imagestreamFollowValue.MatchString(value) {
		return nil, fmt.Errorf("invalid imagestream follow value")
	}
	ns, name, ok := strings.Cut(value, ":")
	if !ok || ns == "" || name == "" {
		return nil, fmt.Errorf("invalid imagestream follow value")
	}
	return &followTarget{namespace: ns, name: name}, nil
}

func streamKey(ns, name string) string {
	return ns + "/" + name
}

// loadStreamForFollow returns an IntegratedStream for ns/name without recursively
// following annotations (raw hop). Missing streams are empty with Exists=false.
func loadStreamForFollow(ctx context.Context, client ctrlruntimeclient.Client, ns, name string) (*IntegratedStream, error) {
	is := &imagev1.ImageStream{}
	if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: ns, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Infof("Base chain: imagestream %s/%s: missing", ns, name)
			return &IntegratedStream{Exists: false}, nil
		}
		return nil, fmt.Errorf("failed to get image stream %s/%s: %w", ns, name, err)
	}
	stream, err := integratedStreamFromImageStream(ns, name, is)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// applyFollowChain walks com.redhat.testplatform.openshift/base links from the
// starting stream and merges tags first-wins. Public starts may not follow into
// private namespaces. Logging uses the greppable "Base chain" prefix (DPTP-5678).
func applyFollowChain(ctx context.Context, client ctrlruntimeclient.Client, startNS, startName string, start *IntegratedStream) (*IntegratedStream, error) {
	if start == nil {
		return nil, fmt.Errorf("nil start stream for %s/%s", startNS, startName)
	}

	type hop struct {
		ns, name string
		stream   *IntegratedStream
	}
	var chain []hop
	visited := map[string]int{}
	publicStart := !isPrivateNamespace(startNS)

	if strings.TrimSpace(start.BaseAnnotation) == "" {
		logrus.Infof("Base chain [%s/%s]: start; base annotation none", startNS, startName)
		return start, nil
	}

	logrus.Infof("Base chain [%s/%s]: start; base annotation %q", startNS, startName, start.BaseAnnotation)

	ns, name := startNS, startName
	stream := start
	for i := 0; i < maxFollowDepth; i++ {
		key := streamKey(ns, name)
		if prev, ok := visited[key]; ok {
			logrus.Warnf("Base chain [%s/%s] #%d imagestream %s: stop: already visited #%d", startNS, startName, i+1, key, prev+1)
			break
		}
		visited[key] = i
		chain = append(chain, hop{ns: ns, name: name, stream: stream})

		raw := stream.BaseAnnotation
		if raw == "" {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; base annotation none: end: no annotation",
				startNS, startName, i+1, key, len(stream.Tags))
			break
		}

		target, err := parseFollowValue(raw)
		if err != nil {
			if publicStart {
				return nil, fmt.Errorf("Base chain: fail: invalid annotation on link #%d", i+1)
			}
			return nil, fmt.Errorf("Base chain: fail: invalid annotation on %s: %w", key, err)
		}
		if target == nil {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; base annotation none: end: no annotation",
				startNS, startName, i+1, key, len(stream.Tags))
			break
		}

		if publicStart && isPrivateNamespace(target.namespace) {
			return nil, fmt.Errorf("Base chain: fail: confidentiality (link #%d is not permitted for public jobs)", i+2)
		}

		logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; base annotation %q → imagestream %s/%s: follow",
			startNS, startName, i+1, key, len(stream.Tags), raw, target.namespace, target.name)

		next, err := loadStreamForFollow(ctx, client, target.namespace, target.name)
		if err != nil {
			return nil, err
		}
		ns, name, stream = target.namespace, target.name, next
		if !next.Exists {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s/%s: missing; end: missing",
				startNS, startName, i+2, target.namespace, target.name)
			chain = append(chain, hop{ns: target.namespace, name: target.name, stream: next})
			break
		}
		// Last allowed hop: include the terminal stream. Fail only if it still
		// points further (would need another iteration beyond maxFollowDepth).
		if i == maxFollowDepth-1 {
			if next.BaseAnnotation != "" {
				return nil, fmt.Errorf("Base chain: fail: follow chain too deep")
			}
			chain = append(chain, hop{ns: target.namespace, name: target.name, stream: next})
			break
		}
	}

	merged := &IntegratedStream{
		Exists:                      start.Exists,
		BaseAnnotation:              start.BaseAnnotation,
		ReleaseControllerConfigName: start.ReleaseControllerConfigName,
		TagSources:                  map[string]coreapi.ObjectReference{},
	}
	contributed := make([]int, len(chain))
	seen := map[string]struct{}{}
	for idx, h := range chain {
		if h.stream == nil {
			continue
		}
		if merged.ReleaseControllerConfigName == "" && h.stream.ReleaseControllerConfigName != "" {
			merged.ReleaseControllerConfigName = h.stream.ReleaseControllerConfigName
		}
		for _, tag := range h.stream.Tags {
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			merged.Tags = append(merged.Tags, tag)
			contributed[idx]++
			if ref, ok := h.stream.TagSources[tag]; ok {
				ref = tagSourceWithProvidingNamespace(ref, h.ns)
				if api.UsableImageStreamTagImportSource(&ref) {
					merged.TagSources[tag] = ref
					continue
				}
			}
			merged.TagSources[tag] = coreapi.ObjectReference{
				Kind: "DockerImage",
				Name: api.QuayImageReference(api.ImageStreamTagReference{
					Namespace: h.ns,
					Name:      h.name,
					Tag:       tag,
				}),
			}
		}
		logrus.Infof("Base chain [%s/%s] summary #%d %s/%s: contributed %d",
			startNS, startName, idx+1, h.ns, h.name, contributed[idx])
	}
	if len(merged.TagSources) == 0 {
		merged.TagSources = nil
	}
	logrus.Infof("Base chain [%s/%s] total: %d tags", startNS, startName, len(merged.Tags))
	return merged, nil
}
