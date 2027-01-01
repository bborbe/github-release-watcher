// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build

import (
	"context"
	"crypto/rand"
	stderrors "errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// BuildJobManifestPath is the repo-relative path of the build recipe the
// dispatcher fetches at the tag. The file is the target repo's own artifact —
// this package renders and applies it, it does not define it.
const BuildJobManifestPath = "hack/build-job.yaml"

// GoModPath is the repo-relative path of the module file whose `go` directive
// the vendor init container's Go image is derived from.
const GoModPath = "go.mod"

// DefaultBuildNamespace is used when the rendered manifest names no namespace.
const DefaultBuildNamespace = "build"

// goDirectivePattern matches the go.mod `go` directive line, e.g. `go 1.27.5`.
// Anchored to the line start so a `toolchain` line or a comment cannot match.
var goDirectivePattern = regexp.MustCompile(`(?m)^go[ \t]+(\d+\.\d+(?:\.\d+)?)[ \t]*$`)

// ParseGoVersion returns the version named by a go.mod `go` directive (e.g.
// "1.27.5" from `go 1.27.5`). An empty slice or a file without a directive
// returns "", leaving the manifest's own vendor image untouched.
func ParseGoVersion(raw []byte) string {
	match := goDirectivePattern.FindSubmatch(raw)
	if len(match) < 2 {
		return ""
	}
	return string(match[1])
}

// VendorGoImage returns the golang image reference for a go.mod `go` directive
// value, e.g. "golang:1.27.5". An empty version yields "" (no override).
func VendorGoImage(goVersion string) string {
	if goVersion == "" {
		return ""
	}
	return "golang:" + goVersion
}

// The canonical template dialect.
//
// These are the tokens `hack/build-job.yaml` carries and `hack/build-cluster.sh`
// renders for the manual path. The watcher renders the same file for the
// automatic path. The names are deliberately the reference renderer's, not
// this package's — a second spelling would mean the repo's template could only
// ever serve one of the two callers.
//
// ⚠️ The two substitution sets are NOT identical, and until 2026-12 they were
// not even a superset relation:
//
//   - reference-only: __DOCKER_REGISTRY__, __NAMESPACE__
//   - watcher-only:   __SERVICE_PATH__, __CONTEXT_PATH__,
//     __DOCKERFILE_PATH__, __NODE_SELECTOR__
//
// The divergence is the defect this file's TokenDockerRegistry and
// TokenNamespace exist to close: a repo whose manifest carried either
// reference-only token skipped with reason=unrendered_token and never built.
// The watcher-only tokens are additions, which is why the reference renderer
// can still render a manifest that names them — it substitutes what it knows
// and leaves the rest, and its callers' templates do not use them.
//
// Nothing at build time can read `hack/build-cluster.sh` (it lives in the
// *target* repo, not this one), so parity cannot be asserted mechanically
// here. It is a review obligation: a token added to the reference renderer is
// added here in the same change, and the "declares every token exactly once"
// spec pins the set this package claims.
// "__PUSH_SECRET__", never a credential. The rule matches on the identifier
// ("Token", "Secret") and cannot tell a placeholder from a secret.
//
//nolint:gosec // G101: every value here is a template placeholder name such as
const (
	// TokenJobName is the Job name, DNS-safe and unique per dispatch.
	TokenJobName = "__JOB_NAME__"
	// TokenRepoURL is the git URL to clone.
	TokenRepoURL = "__REPO_URL__"
	// TokenRef is the git ref to build.
	TokenRef = "__REF__"
	// TokenTag is the image tag to push.
	TokenTag = "__TAG__"
	// TokenDockerfile is the Dockerfile filename, resolved against the dockerfile local.
	TokenDockerfile = "__DOCKERFILE__"
	// TokenImage is the target image repository, without tag.
	TokenImage = "__IMAGE__"
	// TokenPush is "true" or "false".
	TokenPush = "__PUSH__"
	// TokenPushSecret names the dockerconfigjson Secret mounted at /docker-config.
	// It is a parameter, not a constant: a nuke-registry build needs a secret
	// whose `auths` key is the nuke host, and the docker.io one fails at push
	// time — after the build has already run.
	TokenPushSecret = "__PUSH_SECRET__"
	// TokenDeadlineSeconds is the Job's activeDeadlineSeconds.
	TokenDeadlineSeconds = "__DEADLINE_SECONDS__"
	// TokenSourceDateEpoch is the built commit's timestamp in decimal seconds.
	//
	// This is not merely a build arg: the build container compares the cloned
	// commit's own epoch against this literal and exits non-zero on a mismatch,
	// so it must be the real epoch of the commit Ref resolves to.
	TokenSourceDateEpoch = "__SOURCE_DATE_EPOCH__"
	// TokenServicePath is the repo-relative service path, written to the
	// `build.benjamin-borbe.de/service` annotation. An annotation rather than a
	// label because it may contain "/" and a label value may not.
	TokenServicePath = "__SERVICE_PATH__"
	// TokenContextPath is the BuildKit `--local context=`.
	TokenContextPath = "__CONTEXT_PATH__"
	// TokenDockerfilePath is the BuildKit `--local dockerfile=`.
	TokenDockerfilePath = "__DOCKERFILE_PATH__"
	// TokenDockerRegistry is the base-image registry the Dockerfile's FROM
	// lines resolve against, passed as the DOCKER_REGISTRY build-arg.
	//
	// It is NOT the push target. The repo's Makefile.docker says so in as many
	// words: "DOCKER_REGISTRY is the BASE-IMAGE source and PUSH_REGISTRY the
	// push target". The push target is RenderParams.Image, resolved from the
	// destination class; rendering this from the destination would be right
	// only for repos that pull base images from the same host they push to.
	TokenDockerRegistry = "__DOCKER_REGISTRY__"
	// TokenNamespace is the namespace the Job runs in.
	//
	// The dispatcher already defaults an absent namespace to
	// DefaultBuildNamespace after decoding, so rendering the default here and
	// letting the post-decode default apply are the same outcome — but a
	// manifest that carries the token must not skip for want of it.
	TokenNamespace = "__NAMESPACE__"
	// TokenNodeSelector carries ONLY a hostname, never a whole mapping: the
	// template line is flow-style `nodeSelector: {kubernetes.io/hostname:
	// __NODE_SELECTOR__}`, and the block style is invalid YAML.
	//
	// Empty means "no selector at all", which is a line deletion rather than an
	// empty substitution — rendering "" into the flow map yields
	// `{kubernetes.io/hostname: }`, which is not a node selector.
	TokenNodeSelector = "__NODE_SELECTOR__"
	// TokenGitSecret names the generic Secret holding the GitHub App credential
	// (APP_ID, INSTALLATION_ID, PEM_KEY) a private repository's clone credential
	// is minted from. Empty means DefaultGitSecret.
	TokenGitSecret = "__GIT_SECRET__"
	// TokenMintImage is the mint image that turns the App credential into an
	// installation token, pinned by digest. Empty means DefaultMintImage.
	TokenMintImage = "__MINT_IMAGE__"
	// TokenGitAppID is the GitHub App id the mint container authenticates as.
	// Left unreplaced when the dispatcher has no App id, so a manifest that
	// needs it fails closed with ErrUnrenderedToken rather than rendering 0.
	TokenGitAppID = "__GIT_APP_ID__"
	// TokenGitAppInstallationID is the installation id of that App. Left
	// unreplaced when the dispatcher has no installation id, like TokenGitAppID.
	TokenGitAppInstallationID = "__GIT_APP_INSTALLATION_ID__"
)

// nodeSelectorLinePattern matches the whole line carrying the node-selector
// token, so an empty value can remove it rather than leave a broken map.
var nodeSelectorLinePattern = regexp.MustCompile(`(?m)^.*__NODE_SELECTOR__.*\n?`)

// DefaultDockerfile is the Dockerfile filename assumed when a repo's build
// config does not name one.
const DefaultDockerfile = "Dockerfile"

// DefaultDockerRegistry mirrors the reference renderer's DOCKER_REGISTRY
// default (`hack/build-cluster.sh`: `DOCKER_REGISTRY="${DOCKER_REGISTRY:-docker.io}"`).
//
// A constant rather than a per-repo config field: `dockerBuild` has no such
// field and the shared maintainerconfig schema does not model one. 26 checkouts
// in the fleet override it to the nuke mirror; a repo that needs that gets a
// follow-up rather than a silent default.
const DefaultDockerRegistry = "docker.io"

// DefaultGitSecret mirrors the reference renderer's GIT_SECRET default
// (`hack/build-cluster.sh`: `GIT_SECRET="${GIT_SECRET:-git-app}"`).
const DefaultGitSecret = "git-app"

// DefaultMintImage is the mint-token init container's image, pinned by digest.
// The digest must resolve on the prod nuke registry: the template's previous
// pin (sha256:cdda1554…) resolved on no registry, so every mint-template build
// died at Init:ErrImagePull. Mirrors `hack/build-cluster.sh`'s MINT_IMAGE default.
const DefaultMintImage = "docker.prod.nuke.benjamin-borbe.de:443/scripts-mint-iat@sha256:0478f9d8f996d35bd7ac24c2f0c765177ea0121849d676e52207defbf7e046d6"

// ErrUnrenderedToken reports that a token survived substitution.
//
// Creating a Job in this state is worse than not creating one: the pod would
// run `git clone __REPO_URL__` and push `__IMAGE__:__TAG__`, failing minutes
// later with an error that reads like a build bug rather than a contract bug.
// The dispatcher skips on this and records reason=unrendered_token.
var ErrUnrenderedToken = stderrors.New("build job manifest has an unrendered token")

// unrenderedTokenPattern matches any surviving `__TOKEN__` placeholder.
var unrenderedTokenPattern = regexp.MustCompile(`__[A-Z0-9_]+__`)

// RenderParams carries every value the canonical template needs.
//
// Every token is supplied here rather than read out of the manifest, so a
// missing value is a compile-time-shaped omission in the caller instead of a
// literal token in a Job spec. (The count is deliberately not stated: a
// hardcoded number is what let the set drift from the reference renderer's.)
type RenderParams struct {
	// JobName is the unique, DNS-safe Job name for this dispatch.
	JobName string
	// RepoURL is the git URL to clone.
	RepoURL string
	// Ref is the git ref to build, e.g. "refs/tags/v1.2.3".
	Ref string
	// Tag is the image tag, e.g. "v1.2.3".
	Tag string
	// Dockerfile is the Dockerfile filename. Empty means DefaultDockerfile.
	Dockerfile string
	// Image is the target image repository, without tag.
	Image string
	// Push controls whether the build pushes its result.
	Push bool
	// PushSecret names the dockerconfigjson Secret mounted at /docker-config.
	PushSecret string
	// DeadlineSeconds is the Job's activeDeadlineSeconds. Zero leaves the
	// manifest's own value untouched.
	DeadlineSeconds int
	// SourceDateEpoch is the epoch seconds of the commit Ref resolves to.
	SourceDateEpoch int64
	// ServicePath is the repo-relative service path. Callers should pass the
	// owner-qualified form: the template defaults it to the image basename,
	// which makes two repos sharing a basename indistinguishable.
	ServicePath string
	// ContextPath is the BuildKit context local. Empty derives it from
	// ServicePath.
	ContextPath string
	// DockerfilePath is the BuildKit dockerfile local. Empty mirrors ContextPath
	// so the plain "Dockerfile" name stays valid.
	DockerfilePath string
	// DockerRegistry is the base-image registry prefix. Empty means
	// DefaultDockerRegistry. See TokenDockerRegistry for why this is not the
	// push target.
	DockerRegistry string
	// Namespace is the namespace the Job runs in. Empty means
	// DefaultBuildNamespace, which is also what the post-decode default applies.
	Namespace string
	// NodeSelector is a hostname to pin the build to. Empty removes the
	// nodeSelector line entirely — see TokenNodeSelector.
	NodeSelector string
	// VendorGoImage is the golang image the manifest's `vendor` init container
	// runs, derived from the built ref's go.mod `go` directive (e.g.
	// "golang:1.27.5"). Empty leaves the manifest's own image line untouched.
	VendorGoImage string
	// GitSecret names the generic Secret holding the GitHub App credential.
	// Empty means DefaultGitSecret.
	GitSecret string
	// MintImage is the mint image, pinned by digest. Empty means DefaultMintImage.
	MintImage string
	// GitAppID is the GitHub App id the mint container authenticates as. Zero
	// leaves TokenGitAppID unreplaced so the dispatch fails closed.
	GitAppID int64
	// GitAppInstallationID is the installation id of that App. Zero leaves
	// TokenGitAppInstallationID unreplaced so the dispatch fails closed.
	GitAppInstallationID int64
	// BuildkitdGCKeepStorage is the buildkitd --oci-worker-gc-keepstorage value
	// ("Reserved,Free,Maximum" in MB) appended to the build container's
	// BUILDKITD_FLAGS. Empty leaves the manifest's own flags untouched.
	BuildkitdGCKeepStorage string
	// BuildkitdVolumeClaim is the PersistentVolumeClaim that holds the buildkitd
	// state on the data volume. When set, the `buildkitd` emptyDir volume is
	// replaced by that claim and the pod gets fsGroup 1000 so the rootless
	// build container can write it. Empty leaves the manifest's emptyDir alone.
	BuildkitdVolumeClaim string
}

// RenderJob substitutes the canonical tokens into a raw build-job manifest and
// decodes it into a Job.
//
// The rendered text is scanned for surviving tokens before it is decoded: a
// manifest that asks for a value this dispatcher cannot supply is a skip, not a
// Job that fails later.
func RenderJob(ctx context.Context, raw []byte, p RenderParams) (batchv1.Job, error) {
	var job batchv1.Job

	if err := p.validate(ctx); err != nil {
		return job, err
	}

	// An empty node selector deletes its line rather than substituting "": the
	// template uses a flow-style map, and `{kubernetes.io/hostname: }` parses as
	// a broken selector instead of "no selector".
	if p.NodeSelector == "" {
		raw = nodeSelectorLinePattern.ReplaceAll(raw, nil)
	}

	rendered := strings.NewReplacer(p.replacements()...).Replace(string(raw))

	if leftovers := unrenderedTokenPattern.FindAllString(rendered, -1); len(leftovers) > 0 {
		return job, errors.Wrapf(
			ctx, ErrUnrenderedToken,
			"render build job manifest service=%s tag=%s unrendered=%s",
			p.ServicePath, p.Tag, strings.Join(uniqueStrings(leftovers), ","),
		)
	}

	if err := yaml.Unmarshal([]byte(rendered), &job); err != nil {
		return job, errors.Wrapf(
			ctx, err, "parse build job manifest service=%s tag=%s", p.ServicePath, p.Tag,
		)
	}

	// The vendor init container's image is derived from go.mod, not the
	// template's literal pin, so a Go bump that moves go.mod does not leave the
	// build job behind.
	if p.VendorGoImage != "" {
		for i := range job.Spec.Template.Spec.InitContainers {
			if job.Spec.Template.Spec.InitContainers[i].Name == "vendor" {
				job.Spec.Template.Spec.InitContainers[i].Image = p.VendorGoImage
			}
		}
	}

	// The buildkitd cache is unbounded by default: its GC policy is derived from
	// the node's root disk, so a build writes several GB into the root-disk
	// emptyDir and buildkitd never prunes. Cap it here so every repo's manifest
	// gets the same policy without a per-repo template change.
	if p.BuildkitdGCKeepStorage != "" {
		appendBuildkitdGCKeepStorage(&job, p.BuildkitdGCKeepStorage)
	}

	// The buildkitd state sits on the node's root disk by default (emptyDir) and
	// the build's in-use working set cannot be pruned by buildkitd's GC: measured
	// on nuke-k3s-prod-worker-0 2026-12-31 16:41Z, ~17 GiB written in one minute
	// took root free to 11.6 %. Put the state on a PersistentVolumeClaim on the
	// data volume instead.
	if p.BuildkitdVolumeClaim != "" {
		moveBuildkitdToClaim(&job, p.BuildkitdVolumeClaim)
	}

	if job.Namespace == "" {
		job.Namespace = DefaultBuildNamespace
	}
	return job, nil
}

// appendBuildkitdGCKeepStorage adds --oci-worker-gc-keepstorage=<value> to the
// build container's BUILDKITD_FLAGS env. A manifest without that env gets it
// added; a manifest that already carries the flag keeps its own value.
func appendBuildkitdGCKeepStorage(job *batchv1.Job, keepStorage string) {
	flag := "--oci-worker-gc-keepstorage=" + keepStorage
	for i := range job.Spec.Template.Spec.Containers {
		c := &job.Spec.Template.Spec.Containers[i]
		if c.Name != "build" {
			continue
		}
		for j := range c.Env {
			if c.Env[j].Name != "BUILDKITD_FLAGS" {
				continue
			}
			if strings.Contains(c.Env[j].Value, "--oci-worker-gc-keepstorage") {
				return
			}
			c.Env[j].Value = strings.TrimSpace(c.Env[j].Value + " " + flag)
			return
		}
		c.Env = append(c.Env, corev1.EnvVar{Name: "BUILDKITD_FLAGS", Value: flag})
		return
	}
}

// moveBuildkitdToClaim replaces the `buildkitd` emptyDir volume with a
// PersistentVolumeClaim and sets fsGroup 1000 so the rootless build container
// (uid 1000) can write the claim, which kubelet mounts root-owned. A manifest
// without a `buildkitd` volume is left untouched.
func moveBuildkitdToClaim(job *batchv1.Job, claimName string) {
	replaced := false
	for i := range job.Spec.Template.Spec.Volumes {
		v := &job.Spec.Template.Spec.Volumes[i]
		if v.Name != "buildkitd" {
			continue
		}
		v.EmptyDir = nil
		v.HostPath = nil
		v.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: claimName,
		}
		replaced = true
		break
	}
	if !replaced {
		return
	}
	if job.Spec.Template.Spec.SecurityContext == nil {
		job.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	if job.Spec.Template.Spec.SecurityContext.FSGroup == nil {
		fsGroup := int64(1000)
		job.Spec.Template.Spec.SecurityContext.FSGroup = &fsGroup
	}
}

// validate rejects a params set that would render a Job nobody can trace back to
// a release. The epoch is checked explicitly because a zero value passes every
// textual substitution and then fails inside the build container.
func (p RenderParams) validate(ctx context.Context) error {
	if p.JobName == "" {
		return errors.Errorf(ctx, "render build job manifest: missing job name")
	}
	if p.RepoURL == "" {
		return errors.Errorf(ctx, "render build job manifest: missing repo url")
	}
	if p.Ref == "" {
		return errors.Errorf(ctx, "render build job manifest: missing ref")
	}
	if p.Tag == "" {
		return errors.Errorf(ctx, "render build job manifest: missing tag")
	}
	if p.Image == "" {
		return errors.Errorf(ctx, "render build job manifest: missing image")
	}
	if p.SourceDateEpoch <= 0 {
		return errors.Errorf(
			ctx,
			"render build job manifest: missing source date epoch for tag=%s "+
				"(the build container rejects a commit whose epoch differs)",
			p.Tag,
		)
	}
	return nil
}

// replacements returns the substitution pairs in the order the template
// documents them.
func (p RenderParams) replacements() []string {
	dockerfile := p.Dockerfile
	if dockerfile == "" {
		dockerfile = DefaultDockerfile
	}
	contextPath := p.ContextPath
	if contextPath == "" {
		contextPath = contextRoot(p.ServicePath)
	}
	dockerfilePath := p.DockerfilePath
	if dockerfilePath == "" {
		dockerfilePath = contextPath
	}
	dockerRegistry := p.DockerRegistry
	if dockerRegistry == "" {
		dockerRegistry = DefaultDockerRegistry
	}
	namespace := p.Namespace
	if namespace == "" {
		namespace = DefaultBuildNamespace
	}
	gitSecret := p.GitSecret
	if gitSecret == "" {
		gitSecret = DefaultGitSecret
	}
	mintImage := p.MintImage
	if mintImage == "" {
		mintImage = DefaultMintImage
	}

	replacements := []string{
		TokenJobName, p.JobName,
		TokenRepoURL, p.RepoURL,
		TokenRef, p.Ref,
		TokenTag, p.Tag,
		TokenDockerfile, dockerfile,
		TokenImage, p.Image,
		TokenPush, strconv.FormatBool(p.Push),
		TokenPushSecret, p.PushSecret,
		TokenDeadlineSeconds, strconv.Itoa(p.DeadlineSeconds),
		TokenSourceDateEpoch, strconv.FormatInt(p.SourceDateEpoch, 10),
		TokenServicePath, p.ServicePath,
		TokenContextPath, contextPath,
		TokenDockerfilePath, dockerfilePath,
		TokenDockerRegistry, dockerRegistry,
		TokenNamespace, namespace,
		TokenNodeSelector, p.NodeSelector,
		TokenGitSecret, gitSecret,
		TokenMintImage, mintImage,
	}
	// The App ids are only substituted when the dispatcher actually knows
	// them: rendering 0 into a mint-token command would fail inside the pod,
	// where it reads as a build bug. Leaving the token unreplaced makes the
	// dispatch fail closed with ErrUnrenderedToken instead.
	if p.GitAppID > 0 {
		replacements = append(replacements, TokenGitAppID, strconv.FormatInt(p.GitAppID, 10))
	}
	if p.GitAppInstallationID > 0 {
		replacements = append(
			replacements,
			TokenGitAppInstallationID, strconv.FormatInt(p.GitAppInstallationID, 10),
		)
	}
	return replacements
}

// contextRoot maps a service path onto the BuildKit context local. A
// single-service repo builds from /src; a monorepo service from /src/<subdir>.
func contextRoot(servicePath string) string {
	// "owner/name" is a single-service repo: the whole checkout is the context.
	// Anything deeper is a service inside a monorepo, and the context is its
	// path below the repo root.
	parts := strings.Split(strings.Trim(servicePath, "/"), "/")
	if len(parts) <= 2 {
		return "/src"
	}
	return "/src/" + strings.Join(parts[2:], "/")
}

// ImageBase returns the last path segment of s, e.g. "go-skeleton" for
// "bborbe/go-skeleton".
func ImageBase(s string) string {
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

// uniqueStrings removes duplicates while preserving first-seen order, so an
// error naming three distinct leftover tokens does not repeat one four times.
func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// NewJobName derives a unique, DNS-safe Job name for one dispatch.
//
// Unique per run, deliberately: the canonical template requires it, because a
// tag-derived name would collide on a second build of the same tag and a
// finished Job blocks a same-name re-create for its whole TTL. Idempotency is
// the pre-create lookup in the dispatcher, not the name — the name only has to
// make a legitimate re-run possible.
func NewJobName(repo, tag string) string {
	suffix := nowUTC().Format("20060102-150405") + "-" + randomSuffix()
	prefix := dnsLabel("build-" + ImageBase(repo) + "-" + tag)
	// The unique suffix must survive the 63-character cap: truncating the
	// whole name would cut it off for long repo/tag names and let two
	// dispatches (e.g. two destinations in one dispatch) collide on the same
	// Job name, where Create's AlreadyExists would silently skip a build.
	if budget := 63 - 1 - len(suffix); len(prefix) > budget {
		prefix = strings.Trim(prefix[:budget], "-")
	}
	return prefix + "-" + suffix
}

// nowUTC is a package variable so tests can pin the timestamp component.
var nowUTC = func() time.Time { return time.Now().UTC() }

// randomSuffix returns four lowercase alphanumeric characters. A collision only
// matters within the same second, where Create fails with AlreadyExists and the
// dispatcher absorbs it.
func randomSuffix() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "0000"
	}
	out := make([]byte, 4)
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out)
}

// dnsLabel lowercases and reduces s to a DNS-1123 label (max 63 chars), the
// shape Kubernetes requires for object names. Tag characters that are legal in
// git but not in a label ("+", "_") collapse to "-".
func dnsLabel(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	return out
}
