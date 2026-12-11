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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ruckc/pgop/test/utils"
)

// RegisterLocaleTests adds spec.initdb specs into the caller's
// Describe/Context block, which must have deployed the controller into
// `namespace`.
func RegisterLocaleTests() {
	Context("Initdb locale provider", Ordered, func() {
		SetDefaultEventuallyTimeout(5 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)

		const name = "locale-builtin"

		kubectl := func(args ...string) (string, error) {
			out, err := utils.Run(exec.Command("kubectl", append([]string{"-n", namespace}, args...)...))
			return strings.TrimSpace(out), err
		}

		AfterAll(func() {
			_, _ = kubectl("delete", "cluster", name, "--ignore-not-found", "--wait=false")
		})

		It("initializes the Cluster with the builtin C.UTF-8 provider", func() {
			cmd := exec.Command("kubectl", "apply", "-n", namespace, "-f", "-")
			cmd.Stdin = newStringReader(`
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: ` + name + `
spec:
  storage:
    retainPolicy: Delete
  initdb:
    localeProvider: builtin
    locale: C.UTF-8
`)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				out, err := kubectl("exec", name+"-0", "-c", "postgresql", "--",
					"psql", "-U", "pgop_operator", "-d", "postgres", "-tAc",
					"SELECT datlocprovider::text || '/' || datlocale || '/' || datcollate || '/' || datctype FROM pg_database WHERE datname = 'template1'")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(out)).To(Equal("b/C.UTF-8/C.UTF-8/C.UTF-8"))
			}).Should(Succeed())
		})
	})
}
