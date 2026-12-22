//go:build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ruckc/pgop/test/utils"
)

// RegisterVolumePermissionsTests adds the volume ownership specs (PG<=17 on
// a root-owned volume, issue #65; spec.podSecurity and a UID change; the
// read-only root filesystem) into the caller's Describe/Context block, which must have
// deployed the controller into `namespace`. Kind's default local-path
// provisioner ignores fsGroup and hands out a root-owned directory.
func RegisterVolumePermissionsTests() {
	Context("Volume permissions", Ordered, func() {
		SetDefaultEventuallyTimeout(5 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)

		kubectl := func(args ...string) (string, error) {
			out, err := utils.Run(exec.Command("kubectl", append([]string{"-n", namespace}, args...)...))
			return strings.TrimSpace(out), err
		}
		apply := func(manifest string) error {
			cmd := exec.Command("kubectl", "apply", "-n", namespace, "-f", "-")
			cmd.Stdin = newStringReader(manifest)
			_, err := utils.Run(cmd)
			return err
		}

		versions := map[string]string{"volperm-16": "postgres:16", "volperm-17": "postgres:17"}

		// The namespace enforces the "restricted" Pod Security Standard, so
		// every pod here runs without a root container, except during a
		// UID/GID change (see below).
		AfterAll(func() {
			for name := range versions {
				_, _ = kubectl("delete", "cluster", name, "--ignore-not-found", "--wait=false")
			}
		})

		waitReady := func(name string) {
			Eventually(func(g Gomega) {
				out, err := kubectl("get", "cluster", name, "-o", "jsonpath={.status.ready}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("true"))
			}).Should(Succeed())
		}
		psql := func(name, sql string) (string, error) {
			return kubectl("exec", name+"-0", "-c", "postgresql", "--",
				"psql", "-X", "-U", "pgop_operator", "-d", "postgres", "-tAc", sql)
		}

		It("runs an Alpine Cluster as 70:70 with a read-only root filesystem", func() {
			const name = "podsec-alpine"
			DeferCleanup(func() { _, _ = kubectl("delete", "cluster", name, "--ignore-not-found", "--wait=false") })
			Expect(apply(fmt.Sprintf(`
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: %s
spec:
  image: postgres:18-alpine
  podSecurity:
    runAsUser: 70
    runAsGroup: 70
  storage:
    retainPolicy: Delete
`, name))).To(Succeed())
			waitReady(name)

			out, err := psql(name, "SELECT 1")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal("1"))
			out, err = kubectl("exec", name+"-0", "-c", "postgresql", "--", "stat", "-c", "%u:%g", "/var/lib/postgresql/18/docker")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal("70:70"))
			_, err = kubectl("exec", name+"-0", "-c", "postgresql", "--", "touch", "/etc/pgop-rofs-check")
			Expect(err).To(HaveOccurred(), "the root filesystem must be read-only")
		})

		It("changes the UID/GID of an existing Cluster and keeps its data", func() {
			const name = "podsec-uid"
			DeferCleanup(func() { _, _ = kubectl("delete", "cluster", name, "--ignore-not-found", "--wait=false") })
			// Changing the ownership of the volume needs the root init
			// container, which "baseline" permits and "restricted" does not.
			_, err := kubectl("label", "ns", namespace, "--overwrite", "pod-security.kubernetes.io/enforce=baseline")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_, _ = kubectl("label", "ns", namespace, "--overwrite", "pod-security.kubernetes.io/enforce=restricted")
			})
			Expect(apply(fmt.Sprintf(`
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: %s
spec:
  image: postgres:18
  storage:
    retainPolicy: Delete
`, name))).To(Succeed())
			waitReady(name)
			_, err = psql(name, "CREATE TABLE uid_check(v text); INSERT INTO uid_check VALUES ('kept')")
			Expect(err).NotTo(HaveOccurred())

			_, err = kubectl("patch", "cluster", name, "--type=merge",
				"-p", `{"spec":{"podSecurity":{"runAsUser":10999,"runAsGroup":10999}}}`)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				out, err := kubectl("exec", name+"-0", "-c", "postgresql", "--", "id", "-u")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("10999"))
				out, err = psql(name, "SELECT v FROM uid_check")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("kept"))
			}).Should(Succeed())
			waitReady(name)
			out, err := kubectl("exec", name+"-0", "-c", "postgresql", "--", "stat", "-c", "%u:%g", "/var/lib/postgresql/18/docker")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal("10999:10999"))

			// Once the ownership change has rolled out, the root init
			// container is dropped again.
			Eventually(func(g Gomega) {
				out, err := kubectl("get", "statefulset", name, "-o",
					"jsonpath={.metadata.annotations.pgop\\.ruck\\.io/data-owner} {.spec.template.spec.initContainers[*].name}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("10999:10999 data-layout-check"))
			}).Should(Succeed())
			waitReady(name)
			out, err = psql(name, "SELECT v FROM uid_check")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal("kept"))
		})

		for name, image := range versions {
			It("starts a new "+image+" Cluster under the restricted Pod Security Standard", func() {
				Expect(apply(fmt.Sprintf(`
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: %s
spec:
  image: %s
  storage:
    retainPolicy: Delete
`, name, image))).To(Succeed())

				Eventually(func(g Gomega) {
					out, err := kubectl("get", "cluster", name, "-o", "jsonpath={.status.ready}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(Equal("true"))
				}).Should(Succeed())

				out, err := kubectl("exec", name+"-0", "-c", "postgresql", "--",
					"psql", "-U", "pgop_operator", "-d", "postgres", "-tAc", "SELECT 1")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal("1"))

				out, err = kubectl("exec", name+"-0", "-c", "postgresql", "--",
					"stat", "-c", "%u %a", "/var/lib/postgresql/data/pgdata")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal("999 700"))

				out, err = kubectl("get", "statefulset", name, "-o", "jsonpath={.spec.template.spec.initContainers[*].name}")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal("data-layout-check"), "only the non-root layout check")
				out, err = kubectl("get", "cluster", name, "-o",
					`jsonpath={.status.dataLayout} {.status.conditions[?(@.type=="PodSecurityRestricted")].status}`)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal("Subdirectory True"))

				out, err = kubectl("get", "statefulset", name, "-o",
					"jsonpath={.spec.template.spec.containers[0].securityContext.capabilities.add}")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(BeEmpty())
			})
		}
	})
}
