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

package controller

import (
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// envPostgresInitdbArgs is the official image's variable for extra initdb
// arguments. docker-entrypoint.sh splices it into an eval'd command line, so
// every value placed in it must be free of shell syntax (see
// initdbValuePattern).
const envPostgresInitdbArgs = "POSTGRES_INITDB_ARGS"

// Minimum PostgreSQL major versions for the initdb locale options.
const (
	minMajorLocaleProvider = 15 // --locale-provider, --icu-locale
	minMajorBuiltin        = 17 // --locale-provider=builtin, --builtin-locale
	minMajorUnicodeFast    = 18 // builtin locale PG_UNICODE_FAST
)

// builtinLocaleUnicodeFast is the builtin locale added in PostgreSQL 18.
const builtinLocaleUnicodeFast = "PG_UNICODE_FAST"

// initdbLocalePattern and initdbEncodingPattern are the character sets the
// CRD allows for spec.initdb.locale and spec.initdb.encoding. They are checked
// again here, because the values reach an eval in the image's entrypoint and
// a Cluster can predate the CRD rule.
var (
	initdbLocalePattern   = regexp.MustCompile(`^[A-Za-z0-9_.@=-]+$`)
	initdbEncodingPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// initdbArgs returns the initdb arguments for spec.initdb, or "" when it is
// unset. major is the Cluster's PostgreSQL major version.
func initdbArgs(spec *postgresv1alpha1.InitdbSpec, major int) (string, error) {
	if spec == nil {
		return "", nil
	}
	if spec.Locale != "" && !initdbLocalePattern.MatchString(spec.Locale) {
		return "", fmt.Errorf("spec.initdb.locale %q contains characters other than letters, digits and _.@=-", spec.Locale)
	}
	if spec.Encoding != "" && !initdbEncodingPattern.MatchString(spec.Encoding) {
		return "", fmt.Errorf("spec.initdb.encoding %q contains characters other than letters, digits and _-", spec.Encoding)
	}
	if major < minMajorLocaleProvider {
		return "", fmt.Errorf("spec.initdb requires PostgreSQL %d or later; the Cluster runs PostgreSQL %d",
			minMajorLocaleProvider, major)
	}

	args := []string{"--locale-provider=" + string(spec.LocaleProvider)}
	switch spec.LocaleProvider {
	case postgresv1alpha1.LocaleProviderLibc:
		if spec.Locale != "" {
			args = append(args, "--locale="+spec.Locale)
		}
	case postgresv1alpha1.LocaleProviderICU:
		if spec.Locale == "" {
			return "", fmt.Errorf("spec.initdb.locale is required for the icu provider")
		}
		args = append(args, "--icu-locale="+spec.Locale)
	case postgresv1alpha1.LocaleProviderBuiltin:
		if major < minMajorBuiltin {
			return "", fmt.Errorf("the builtin locale provider requires PostgreSQL %d or later; the Cluster runs PostgreSQL %d",
				minMajorBuiltin, major)
		}
		switch spec.Locale {
		case "C", "C.UTF-8":
		case builtinLocaleUnicodeFast:
			if major < minMajorUnicodeFast {
				return "", fmt.Errorf("the builtin locale %s requires PostgreSQL %d or later; the Cluster runs PostgreSQL %d",
					builtinLocaleUnicodeFast, minMajorUnicodeFast, major)
			}
		default:
			return "", fmt.Errorf("the builtin provider supports the locales C, C.UTF-8 and %s, not %q",
				builtinLocaleUnicodeFast, spec.Locale)
		}
		if spec.Locale != "C" && spec.Encoding != "" && !isUTF8(spec.Encoding) {
			return "", fmt.Errorf("the builtin locale %s requires the UTF8 encoding, not %q", spec.Locale, spec.Encoding)
		}
		// initdb still takes LC_COLLATE and LC_CTYPE from the image's
		// environment (LANG), and PostgreSQL uses LC_CTYPE for a few things
		// the builtin provider does not cover, such as the full-text search
		// parser. Set them to the matching C locale so the database does not
		// depend on the image's C library locales.
		libcLocale := "C"
		if spec.Locale != "C" {
			libcLocale = "C.UTF-8"
		}
		args = append(args, "--locale="+libcLocale, "--builtin-locale="+spec.Locale)
	default:
		return "", fmt.Errorf("unknown spec.initdb.localeProvider %q", spec.LocaleProvider)
	}
	switch {
	case spec.Encoding != "":
		args = append(args, "--encoding="+spec.Encoding)
	case spec.LocaleProvider == postgresv1alpha1.LocaleProviderBuiltin:
		// --locale=C would otherwise make initdb choose SQL_ASCII.
		args = append(args, "--encoding=UTF8")
	}
	return strings.Join(args, " "), nil
}

// isUTF8 reports whether encoding names UTF8, which initdb also accepts as
// UTF-8, utf_8 or UNICODE.
func isUTF8(encoding string) bool {
	e := strings.NewReplacer("-", "", "_", "").Replace(strings.ToUpper(encoding))
	return e == "UTF8" || e == "UNICODE"
}

// initdbEnv returns the POSTGRES_INITDB_ARGS variable for the Cluster, or nil
// when spec.initdb is unset, so Clusters without it keep an unchanged pod
// template.
func initdbEnv(cluster *postgresv1alpha1.Cluster) ([]corev1.EnvVar, error) {
	if cluster.Spec.Initdb == nil {
		return nil, nil
	}
	major, err := resolvePostgresMajor(cluster)
	if err != nil {
		return nil, err
	}
	args, err := initdbArgs(cluster.Spec.Initdb, major)
	if err != nil {
		return nil, err
	}
	return []corev1.EnvVar{{Name: envPostgresInitdbArgs, Value: args}}, nil
}
