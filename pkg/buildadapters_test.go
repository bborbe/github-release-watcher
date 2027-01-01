// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// dockerConfig builds a dockerconfigjson payload for the given auths map.
func dockerConfig(auths map[string]map[string]string) []byte {
	raw, err := json.Marshal(map[string]any{"auths": auths})
	Expect(err).NotTo(HaveOccurred())
	return raw
}

// basicAuth builds the `auth` field docker writes: base64("user:password").
func basicAuth(user, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}

var _ = Describe("BuildCredentialReader", func() {
	var (
		ctx    context.Context
		reader build.CredentialReader
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	// newReader returns a reader backed by a clientset holding one Secret.
	// A nil payload omits the Secret entirely.
	newReader := func(payload []byte) build.CredentialReader {
		clientset := fake.NewSimpleClientset()
		if payload != nil {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "buildkit-push",
					Namespace: "build",
				},
				Type: corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{".dockerconfigjson": payload},
			}
			_, err := clientset.CoreV1().Secrets("build").Create(
				ctx, secret, metav1.CreateOptions{},
			)
			Expect(err).NotTo(HaveOccurred())
		}
		return pkg.NewBuildCredentialReader(clientset)
	}

	It("reads the legacy index.docker.io key docker login writes", func() {
		// This is the key a real `docker login` produces, and the one the
		// rendered Job's mounted secret carries.
		reader = newReader(dockerConfig(map[string]map[string]string{
			"https://index.docker.io/v1/": {"auth": basicAuth("robot", "s3cret")},
		}))

		creds, err := reader.Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.Username).To(Equal("robot"))
		Expect(creds.Password).To(Equal("s3cret"))
	})

	It("reads the short docker.io key too", func() {
		reader = newReader(dockerConfig(map[string]map[string]string{
			"docker.io": {"username": "robot", "password": "s3cret"},
		}))

		creds, err := reader.Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.Username).To(Equal("robot"))
		Expect(creds.Password).To(Equal("s3cret"))
	})

	It("reads a registry host that carries a port", func() {
		reader = newReader(dockerConfig(map[string]map[string]string{
			"docker.prod.nuke.benjamin-borbe.de:443": {
				"auth": basicAuth("robot", "s3cret"),
			},
		}))

		creds, err := reader.Credentials(
			ctx, "build", "buildkit-push",
			"docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.Username).To(Equal("robot"))
		Expect(creds.Password).To(Equal("s3cret"))
	})

	It("returns zero credentials when the Secret is absent", func() {
		// A repo with no push secret must keep probing anonymously rather than
		// failing the dispatch — that is the behaviour every caller had before.
		reader = newReader(nil)

		creds, err := reader.Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.IsZero()).To(BeTrue())
	})

	It("returns zero credentials when no auth entry names the registry", func() {
		reader = newReader(dockerConfig(map[string]map[string]string{
			"ghcr.io": {"auth": basicAuth("robot", "s3cret")},
		}))

		creds, err := reader.Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.IsZero()).To(BeTrue())
	})

	It("returns zero credentials when the Secret carries no dockerconfigjson key", func() {
		clientset := fake.NewSimpleClientset()
		_, err := clientset.CoreV1().Secrets("build").Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "buildkit-push", Namespace: "build"},
			Data:       map[string][]byte{"other": []byte("x")},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		creds, err := pkg.NewBuildCredentialReader(clientset).Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(creds.IsZero()).To(BeTrue())
	})

	It("never echoes the payload when the dockerconfigjson cannot be decoded", func() {
		// The payload IS the credential; a decode error that quotes it would
		// put the secret in a log line and a task file.
		reader = newReader([]byte("s3cret-not-json"))

		_, err := reader.Credentials(
			ctx, "build", "buildkit-push", "docker.io/bborbe/example:v1.2.3",
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("s3cret-not-json"))
	})
})

var _ = Describe("BuildJobLister", func() {
	It("reads the destination annotation into ActiveJob.Destination", func() {
		ctx := context.Background()
		annotated := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "build-example-v1-2-3-annotated",
				Namespace: build.DefaultBuildNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/component": "build",
					"app.kubernetes.io/version":   "v1.2.3",
				},
				Annotations: map[string]string{
					"build.benjamin-borbe.de/service": "bborbe/example",
					build.DestinationAnnotation:       "dockerhub",
				},
			},
		}
		unannotated := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "build-example-v1-2-3-plain",
				Namespace: build.DefaultBuildNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/component": "build",
					"app.kubernetes.io/version":   "v1.2.3",
				},
			},
		}
		clientset := fake.NewSimpleClientset(annotated, unannotated)

		active, err := pkg.NewBuildJobLister(clientset).ActiveByTag(ctx, "v1.2.3")
		Expect(err).NotTo(HaveOccurred())
		Expect(active).To(HaveLen(2))
		byName := map[string]build.ActiveJob{}
		for _, a := range active {
			byName[a.Name] = a
		}
		Expect(byName["build-example-v1-2-3-annotated"].Destination).
			To(Equal(build.Destination("dockerhub")))
		Expect(byName["build-example-v1-2-3-plain"].Destination).To(BeEmpty())
	})
})

var _ = Describe("BuildkitdVolumeClaimManager", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("creates the claim on Ensure and is idempotent", func() {
		clientset := fake.NewSimpleClientset()
		m := pkg.NewBuildkitdVolumeClaimManager(clientset)
		Expect(m.Ensure(ctx, "build", "build-x-buildkitd")).To(Succeed())
		Expect(m.Ensure(ctx, "build", "build-x-buildkitd")).To(Succeed())
		claim, err := clientset.CoreV1().PersistentVolumeClaims("build").Get(
			ctx, "build-x-buildkitd", metav1.GetOptions{},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(claim.Labels["app.kubernetes.io/component"]).To(Equal("buildkitd-state"))
	})

	It("deletes a claim whose Job is gone or terminal and keeps an active one", func() {
		old := metav1.NewTime(time.Now().Add(-10 * time.Minute))
		claimLabels := map[string]string{"app.kubernetes.io/component": "buildkitd-state"}
		jobLabels := map[string]string{"app.kubernetes.io/name": "image-build"}
		claimActive := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "build-active-buildkitd", Namespace: "build",
			Labels: claimLabels, CreationTimestamp: old,
		}}
		claimDone := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "build-done-buildkitd", Namespace: "build",
			Labels: claimLabels, CreationTimestamp: old,
		}}
		claimOrphan := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "build-gone-buildkitd", Namespace: "build",
			Labels: claimLabels, CreationTimestamp: old,
		}}
		activeJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "build-active", Namespace: "build", Labels: jobLabels,
		}}
		doneJob := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name: "build-done", Namespace: "build", Labels: jobLabels,
			},
			Status: batchv1.JobStatus{Succeeded: 1},
		}
		clientset := fake.NewSimpleClientset(
			claimActive, claimDone, claimOrphan, activeJob, doneJob,
		)
		m := pkg.NewBuildkitdVolumeClaimManager(clientset)
		Expect(m.DeleteOrphans(ctx, "build")).To(Succeed())

		_, err := clientset.CoreV1().PersistentVolumeClaims("build").Get(
			ctx, "build-active-buildkitd", metav1.GetOptions{},
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientset.CoreV1().PersistentVolumeClaims("build").Get(
			ctx, "build-done-buildkitd", metav1.GetOptions{},
		)
		Expect(err).To(HaveOccurred())
		_, err = clientset.CoreV1().PersistentVolumeClaims("build").Get(
			ctx, "build-gone-buildkitd", metav1.GetOptions{},
		)
		Expect(err).To(HaveOccurred())
	})

	It("spares a fresh claim with no Job yet", func() {
		claimLabels := map[string]string{"app.kubernetes.io/component": "buildkitd-state"}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "build-fresh-buildkitd", Namespace: "build",
			Labels: claimLabels, CreationTimestamp: metav1.NewTime(time.Now()),
		}}
		clientset := fake.NewSimpleClientset(claim)
		m := pkg.NewBuildkitdVolumeClaimManager(clientset)
		Expect(m.DeleteOrphans(ctx, "build")).To(Succeed())
		_, err := clientset.CoreV1().PersistentVolumeClaims("build").Get(
			ctx, "build-fresh-buildkitd", metav1.GetOptions{},
		)
		Expect(err).NotTo(HaveOccurred())
	})
})
