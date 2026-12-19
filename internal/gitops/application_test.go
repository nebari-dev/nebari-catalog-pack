package gitops

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func testBuilder() Builder {
	return Builder{
		Project:   "nebari-apps",
		Namespace: "nebari-system",
		SyncWave:  "7",
		ManagedBy: "nebari-catalog-pack",
		PartOf:    "nebari-packs",
		Domain:    "nebari.example.com",
	}
}

func ociRequest() InstallRequest {
	return InstallRequest{
		PackName:    "nebari-lgtm-pack",
		AppName:     "lgtm-pack",
		Version:     "0.1.3",
		Source:      SourceOCI,
		OCIRepoURL:  "quay.io/nebari/charts",
		Chart:       "nebari-lgtm-pack",
		DisplayName: "Grafana",
		Description: "Observability",
		Icon:        "https://grafana.com/x.svg",
		Category:    "Observability",
	}
}

// parse round-trips rendered YAML into the typed Application, failing the test
// if the output is not exactly one document.
func parse(t *testing.T, out string) Application {
	t.Helper()
	if strings.Contains(out, "\n---") || strings.HasPrefix(out, "---") {
		t.Fatalf("rendered manifest has more than one document:\n%s", out)
	}
	var app Application
	if err := yaml.UnmarshalStrict([]byte(out), &app); err != nil {
		t.Fatalf("rendered manifest is not a valid Application: %v\n---\n%s", err, out)
	}
	return app
}

func TestRenderOCI(t *testing.T) {
	out, err := testBuilder().Render(ociRequest())
	if err != nil {
		t.Fatal(err)
	}
	app := parse(t, out)

	checks := []struct {
		field, got, want string
	}{
		{"apiVersion", app.APIVersion, "argoproj.io/v1alpha1"},
		{"kind", app.Kind, "Application"},
		{"metadata.name", app.Metadata.Name, "lgtm-pack"},
		{"metadata.namespace", app.Metadata.Namespace, "argocd"},
		{"part-of", app.Metadata.Labels["app.kubernetes.io/part-of"], "nebari-packs"},
		{"managed-by", app.Metadata.Labels["app.kubernetes.io/managed-by"], "nebari-catalog-pack"},
		{"sync-wave", app.Metadata.Annotations["argocd.argoproj.io/sync-wave"], "7"},
		{"project", app.Spec.Project, "nebari-apps"},
		{"repoURL", app.Spec.Source.RepoURL, "quay.io/nebari/charts"},
		{"chart", app.Spec.Source.Chart, "nebari-lgtm-pack"},
		{"targetRevision", app.Spec.Source.TargetRevision, "0.1.3"},
		{"releaseName", app.Spec.Source.Helm.ReleaseName, "lgtm-pack"},
		{"destination.namespace", app.Spec.Destination.Namespace, "nebari-system"},
		{"managed label", app.Spec.SyncPolicy.ManagedNamespaceMetadata.Labels["nebari.dev/managed"], "true"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.field, c.got, c.want)
		}
	}
	if app.Spec.Source.Path != "" {
		t.Errorf("OCI source must not set path, got %q", app.Spec.Source.Path)
	}

	var values map[string]any
	if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
		t.Fatalf("helm values are not YAML: %v", err)
	}
	na, _ := values["nebariapp"].(map[string]any)
	if na["hostname"] != "lgtm-pack.nebari.example.com" {
		t.Errorf("nebariapp.hostname = %v", na["hostname"])
	}
	lp, _ := na["landingPage"].(map[string]any)
	if lp["displayName"] != "Grafana" || lp["category"] != "Observability" {
		t.Errorf("landingPage = %v", lp)
	}
}

func TestRenderGitSource(t *testing.T) {
	out, err := testBuilder().Render(InstallRequest{
		PackName:    "nebari-lgtm-pack",
		Source:      SourceGit,
		GitRepoURL:  "https://github.com/nebari-dev/nebari-lgtm-pack.git",
		GitPath:     ".",
		GitRevision: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	app := parse(t, out)
	if app.Spec.Source.RepoURL != "https://github.com/nebari-dev/nebari-lgtm-pack.git" {
		t.Errorf("git repoURL = %q", app.Spec.Source.RepoURL)
	}
	if app.Spec.Source.Chart != "" {
		t.Errorf("git source must not emit a chart field: %q", app.Spec.Source.Chart)
	}
	if app.Spec.Source.Path != "." || app.Spec.Source.TargetRevision != "main" {
		t.Errorf("git path/revision = %q/%q", app.Spec.Source.Path, app.Spec.Source.TargetRevision)
	}
}

func TestRenderOverrides(t *testing.T) {
	r := ociRequest()
	r.NamespaceOverride = "monitoring"
	r.SyncWaveOverride = "-2"
	r.ValuesOverride = "nebariapp:\n  enabled: false\nreplicas: 2\n"
	out, err := testBuilder().Render(r)
	if err != nil {
		t.Fatal(err)
	}
	app := parse(t, out)
	if app.Spec.Destination.Namespace != "monitoring" {
		t.Errorf("namespace = %q", app.Spec.Destination.Namespace)
	}
	if app.Metadata.Annotations["argocd.argoproj.io/sync-wave"] != "-2" {
		t.Errorf("sync-wave = %q", app.Metadata.Annotations["argocd.argoproj.io/sync-wave"])
	}
	if app.Spec.Source.Helm.Values != r.ValuesOverride {
		t.Errorf("values = %q, want %q", app.Spec.Source.Helm.Values, r.ValuesOverride)
	}
}

// TestRenderRejectsInvalidInput covers fields that reach the manifest from a
// request. Each case must fail validation; none may produce a manifest.
func TestRenderRejectsInvalidInput(t *testing.T) {
	twoDocs := "nebari-system\n---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding"
	tests := []struct {
		name   string
		mutate func(*InstallRequest)
		field  string
	}{
		{"namespace with a second document", func(r *InstallRequest) { r.NamespaceOverride = twoDocs }, "namespace"},
		{"namespace with a newline", func(r *InstallRequest) { r.NamespaceOverride = "nebari-system\n  project: foundational" }, "namespace"},
		{"namespace upper case", func(r *InstallRequest) { r.NamespaceOverride = "Nebari" }, "namespace"},
		{"namespace too long", func(r *InstallRequest) { r.NamespaceOverride = strings.Repeat("a", 64) }, "namespace"},
		{"namespace with a dot", func(r *InstallRequest) { r.NamespaceOverride = "a.b" }, "namespace"},
		{"syncWave with a quote", func(r *InstallRequest) { r.SyncWaveOverride = "7\"\n  extra: \"x" }, "syncWave"},
		{"syncWave not a number", func(r *InstallRequest) { r.SyncWaveOverride = "seven" }, "syncWave"},
		{"syncWave float", func(r *InstallRequest) { r.SyncWaveOverride = "1.5" }, "syncWave"},
		{"values not a mapping", func(r *InstallRequest) { r.ValuesOverride = "- a\n- b\n" }, "values"},
		{"values scalar", func(r *InstallRequest) { r.ValuesOverride = "just a string" }, "values"},
		{"values malformed", func(r *InstallRequest) { r.ValuesOverride = "a: [1, 2" }, "values"},
		{"app name traversal", func(r *InstallRequest) { r.AppName = "../other" }, "application name"},
		{"app name with newline", func(r *InstallRequest) { r.AppName = "x\nkind: Secret" }, "application name"},
		{"unknown source", func(r *InstallRequest) { r.Source = "http" }, "source"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := ociRequest()
			tc.mutate(&r)
			out, err := testBuilder().Render(r)
			if err == nil {
				t.Fatalf("expected a validation error, got manifest:\n%s", out)
			}
			if out != "" {
				t.Fatalf("a manifest was returned alongside the error:\n%s", out)
			}
			ve, ok := err.(*ValidationError)
			if !ok {
				t.Fatalf("error %v (%T) is not a *ValidationError", err, err)
			}
			if ve.Field != tc.field {
				t.Fatalf("ValidationError.Field = %q, want %q", ve.Field, tc.field)
			}
		})
	}
}

// TestRenderKeepsSpecialCharactersInsideFields checks that newlines, document
// markers and quotes in pack metadata and values stay inside the field they
// were written to.
func TestRenderKeepsSpecialCharactersInsideFields(t *testing.T) {
	special := "x\"\n---\nkind: ClusterRoleBinding\n  extra: true"
	r := ociRequest()
	r.Description = special
	r.DisplayName = special
	r.Icon = special
	r.ValuesOverride = "note: |\n  ---\n  kind: ClusterRoleBinding\n"
	out, err := testBuilder().Render(r)
	if err != nil {
		t.Fatal(err)
	}
	app := parse(t, out)
	if app.Spec.Source.Helm.Values != r.ValuesOverride {
		t.Errorf("values changed in transit: %q", app.Spec.Source.Helm.Values)
	}

	r.ValuesOverride = ""
	out, err = testBuilder().Render(r)
	if err != nil {
		t.Fatal(err)
	}
	app = parse(t, out)
	var values struct {
		NebariApp struct {
			LandingPage struct {
				DisplayName string `json:"displayName"`
				Description string `json:"description"`
				Icon        string `json:"icon"`
			} `json:"landingPage"`
		} `json:"nebariapp"`
	}
	if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
		t.Fatalf("values: %v", err)
	}
	lp := values.NebariApp.LandingPage
	if lp.DisplayName != special || lp.Description != special || lp.Icon != special {
		t.Errorf("landing page fields were altered: %+v", lp)
	}
}

func TestRenderRejectsBadBuilderDefaults(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Builder)
	}{
		{"default namespace", func(b *Builder) { b.Namespace = "bad namespace" }},
		{"default sync wave", func(b *Builder) { b.SyncWave = "" }},
		{"project", func(b *Builder) { b.Project = "" }},
		{"part-of label", func(b *Builder) { b.PartOf = "has spaces" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := testBuilder()
			tc.mutate(&b)
			if _, err := b.Render(ociRequest()); !IsValidationError(err) {
				t.Fatalf("expected a validation error, got %v", err)
			}
		})
	}
}
