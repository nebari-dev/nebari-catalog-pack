// Package gitops generates ArgoCD Application manifests for software packs and
// commits them into the GitOps repository ArgoCD watches.
//
// The manifest shape mirrors the established nebari-packs convention: part-of
// "nebari-packs", sync-wave "7", destination namespace "nebari-system" opted in
// via nebari.dev/managed=true, and a Helm values block carrying the nebariapp +
// landingPage contract the nebari-operator consumes. Generated Applications
// default to the "nebari-apps" AppProject that NIC provides for software packs.
//
// The Application is built as a typed value and marshalled with
// sigs.k8s.io/yaml, so request fields always land in the field they were meant
// for and can never add fields or documents to the file.
package gitops

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// SourceType selects where the chart is pulled from.
type SourceType string

const (
	// SourceOCI pulls the chart from the OCI registry (quay.io/nebari/charts).
	SourceOCI SourceType = "oci"
	// SourceGit pulls the chart from a git repo (github.com/nebari-dev/<name>).
	SourceGit SourceType = "git"
)

// argoNamespace is where generated Applications live.
const argoNamespace = "argocd"

// InstallRequest is a resolved request to install one pack.
type InstallRequest struct {
	// PackName is the chart/registry name, e.g. "nebari-lgtm-pack".
	PackName string
	// AppName is the ArgoCD Application name and the apps/<AppName>.yaml file
	// stem. Defaults to PackName.
	AppName string
	// Version is the chart version (OCI tag / git tag). For git sources this is
	// used as targetRevision; if empty, GitRevision is used.
	Version string
	// Source selects OCI vs git.
	Source SourceType

	// Hostname for the NebariApp (routing/TLS). When empty and Domain is set on
	// the builder, it is derived as <AppName>.<Domain>.
	Hostname string
	// ValuesOverride, when set, REPLACES the generated values block entirely and
	// is written as spec.source.helm.values. It is the user-edited YAML from the
	// values drawer (which starts from DefaultValues) and must be a YAML mapping.
	ValuesOverride string
	// NamespaceOverride / SyncWaveOverride, when set, override the builder's
	// defaults for spec.destination.namespace and the sync-wave annotation.
	NamespaceOverride string
	SyncWaveOverride  string

	// OCIRepoURL / Chart are used for SourceOCI (e.g. "quay.io/nebari/charts").
	OCIRepoURL string
	Chart      string
	// GitRepoURL / GitPath / GitRevision are used for SourceGit.
	GitRepoURL  string
	GitPath     string
	GitRevision string

	// LandingPage drives the operator's app gallery entry. Optional.
	DisplayName string
	Description string
	Icon        string
	Category    string
}

// Builder renders InstallRequests into Application YAML using shared conventions.
type Builder struct {
	Project   string
	Namespace string
	SyncWave  string
	ManagedBy string
	PartOf    string
	Domain    string
}

// ValidationError reports a request field that cannot be used. Callers map it
// to a client error (HTTP 400) rather than a server error.
type ValidationError struct {
	Field  string
	Value  string
	Reason string
}

func (e *ValidationError) Error() string {
	v := e.Value
	if len(v) > 64 {
		v = v[:64] + "..."
	}
	return fmt.Sprintf("invalid %s %q: %s", e.Field, v, e.Reason)
}

// IsValidationError reports whether err is (or wraps) a ValidationError.
func IsValidationError(err error) bool {
	var ve *ValidationError
	return errors.As(err, &ve)
}

// ApplicationFilename returns the file name (no directory) for a request.
func (b Builder) ApplicationFilename(r InstallRequest) string {
	return appName(r) + ".yaml"
}

// Application is the subset of argoproj.io/v1alpha1 Application the catalog
// writes.
type Application struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   ObjectMeta      `json:"metadata"`
	Spec       ApplicationSpec `json:"spec"`
}

// ObjectMeta is the subset of Kubernetes object metadata the catalog sets.
type ObjectMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Finalizers  []string          `json:"finalizers,omitempty"`
}

// ApplicationSpec mirrors the fields of an Application spec the catalog sets.
type ApplicationSpec struct {
	Project     string                 `json:"project"`
	Source      ApplicationSource      `json:"source"`
	Destination ApplicationDestination `json:"destination"`
	SyncPolicy  SyncPolicy             `json:"syncPolicy"`
}

// ApplicationSource is a Helm chart from an OCI registry or a git path.
type ApplicationSource struct {
	RepoURL        string     `json:"repoURL"`
	Chart          string     `json:"chart,omitempty"`
	Path           string     `json:"path,omitempty"`
	TargetRevision string     `json:"targetRevision"`
	Helm           HelmSource `json:"helm"`
}

// HelmSource carries the release name and the values block.
type HelmSource struct {
	ReleaseName string `json:"releaseName"`
	Values      string `json:"values,omitempty"`
}

// ApplicationDestination is the target cluster and namespace.
type ApplicationDestination struct {
	Server    string `json:"server"`
	Namespace string `json:"namespace"`
}

// SyncPolicy is the automated sync configuration.
type SyncPolicy struct {
	ManagedNamespaceMetadata *ManagedNamespaceMetadata `json:"managedNamespaceMetadata,omitempty"`
	Automated                *SyncPolicyAutomated      `json:"automated,omitempty"`
	SyncOptions              []string                  `json:"syncOptions,omitempty"`
	Retry                    *RetryStrategy            `json:"retry,omitempty"`
}

// ManagedNamespaceMetadata labels the namespace Argo CD creates.
type ManagedNamespaceMetadata struct {
	Labels map[string]string `json:"labels,omitempty"`
}

// SyncPolicyAutomated enables automated sync.
type SyncPolicyAutomated struct {
	Prune      bool `json:"prune"`
	SelfHeal   bool `json:"selfHeal"`
	AllowEmpty bool `json:"allowEmpty"`
}

// RetryStrategy controls sync retries.
type RetryStrategy struct {
	Limit   int64   `json:"limit"`
	Backoff Backoff `json:"backoff"`
}

// Backoff is the retry backoff.
type Backoff struct {
	Duration    string `json:"duration"`
	Factor      int64  `json:"factor"`
	MaxDuration string `json:"maxDuration"`
}

// Build validates a request and returns the typed Application.
func (b Builder) Build(r InstallRequest) (*Application, error) {
	name := appName(r)
	if err := validateName(name); err != nil {
		return nil, err
	}
	namespace := orStr(r.NamespaceOverride, b.Namespace)
	if err := validateNamespace(namespace); err != nil {
		return nil, err
	}
	syncWave := orStr(r.SyncWaveOverride, b.SyncWave)
	if err := validateSyncWave(syncWave); err != nil {
		return nil, err
	}
	if err := validateProject(b.Project); err != nil {
		return nil, err
	}
	hostname := b.hostnameFor(r)
	if hostname != "" {
		if errs := validation.IsDNS1123Subdomain(hostname); len(errs) > 0 {
			return nil, &ValidationError{Field: "hostname", Value: hostname, Reason: strings.Join(errs, "; ")}
		}
	}

	values, err := b.valuesYAML(r, hostname)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.ValuesOverride) != "" {
		if err := validateValues(r.ValuesOverride); err != nil {
			return nil, err
		}
		values = strings.TrimRight(r.ValuesOverride, "\n") + "\n"
	}

	src := ApplicationSource{Helm: HelmSource{ReleaseName: name, Values: values}}
	switch r.Source {
	case SourceGit:
		src.RepoURL = r.GitRepoURL
		src.TargetRevision = r.GitRevision
		src.Path = r.GitPath
	case SourceOCI, "":
		src.RepoURL = r.OCIRepoURL
		src.Chart = r.Chart
		src.TargetRevision = r.Version
	default:
		return nil, &ValidationError{Field: "source", Value: string(r.Source), Reason: "must be oci or git"}
	}

	labels := map[string]string{}
	if b.PartOf != "" {
		labels["app.kubernetes.io/part-of"] = b.PartOf
	}
	if b.ManagedBy != "" {
		labels["app.kubernetes.io/managed-by"] = b.ManagedBy
	}
	for k, v := range labels {
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			return nil, &ValidationError{Field: "label " + k, Value: v, Reason: strings.Join(errs, "; ")}
		}
	}

	return &Application{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "Application",
		Metadata: ObjectMeta{
			Name:        name,
			Namespace:   argoNamespace,
			Labels:      labels,
			Annotations: map[string]string{"argocd.argoproj.io/sync-wave": syncWave},
			Finalizers:  []string{"resources-finalizer.argocd.argoproj.io"},
		},
		Spec: ApplicationSpec{
			Project: b.Project,
			Source:  src,
			Destination: ApplicationDestination{
				Server:    "https://kubernetes.default.svc",
				Namespace: namespace,
			},
			SyncPolicy: SyncPolicy{
				ManagedNamespaceMetadata: &ManagedNamespaceMetadata{
					Labels: map[string]string{"nebari.dev/managed": "true"},
				},
				Automated: &SyncPolicyAutomated{Prune: true, SelfHeal: true, AllowEmpty: false},
				SyncOptions: []string{
					"CreateNamespace=true",
					"ServerSideApply=true",
					"SkipDryRunOnMissingResource=true",
				},
				Retry: &RetryStrategy{
					Limit:   5,
					Backoff: Backoff{Duration: "5s", Factor: 2, MaxDuration: "3m"},
				},
			},
		},
	}, nil
}

// Render produces the Application manifest YAML for a request.
func (b Builder) Render(r InstallRequest) (string, error) {
	app, err := b.Build(r)
	if err != nil {
		return "", err
	}
	out, err := yaml.Marshal(app)
	if err != nil {
		return "", fmt.Errorf("marshal application: %w", err)
	}
	return string(out), nil
}

// hostnameFor resolves the NebariApp hostname: explicit, else <app>.<domain>.
func (b Builder) hostnameFor(r InstallRequest) string {
	if r.Hostname != "" {
		return r.Hostname
	}
	if b.Domain != "" {
		return appName(r) + "." + b.Domain
	}
	return ""
}

// DefaultValues returns the generated values block (column 0) that prefills the
// values drawer, so the user edits from the catalog's nebariapp/landingPage
// contract rather than a blank slate.
func (b Builder) DefaultValues(r InstallRequest) string {
	v, err := b.valuesYAML(r, b.hostnameFor(r))
	if err != nil {
		return ""
	}
	return v
}

type packValues struct {
	NebariApp nebariAppValues `json:"nebariapp"`
}

type nebariAppValues struct {
	Enabled     bool              `json:"enabled"`
	Hostname    string            `json:"hostname,omitempty"`
	LandingPage landingPageValues `json:"landingPage"`
}

type landingPageValues struct {
	Enabled     bool   `json:"enabled"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Category    string `json:"category,omitempty"`
}

// valuesYAML builds the Helm values block (nebariapp + landingPage).
func (b Builder) valuesYAML(r InstallRequest, hostname string) (string, error) {
	out, err := yaml.Marshal(packValues{NebariApp: nebariAppValues{
		Enabled:  true,
		Hostname: hostname,
		LandingPage: landingPageValues{
			Enabled:     true,
			DisplayName: orStr(r.DisplayName, r.PackName),
			Description: r.Description,
			Icon:        r.Icon,
			Category:    r.Category,
		},
	}})
	if err != nil {
		return "", fmt.Errorf("marshal values: %w", err)
	}
	return string(out), nil
}

func appName(r InstallRequest) string {
	if r.AppName != "" {
		return r.AppName
	}
	return r.PackName
}

// validateName rejects path traversal and names Kubernetes would not accept for
// an Application (the name is also the apps/<name>.yaml file stem).
func validateName(name string) error {
	if name == "" {
		return &ValidationError{Field: "application name", Reason: "is empty"}
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return &ValidationError{Field: "application name", Value: name, Reason: "must not contain path separators or '..'"}
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return &ValidationError{Field: "application name", Value: name, Reason: strings.Join(errs, "; ")}
	}
	return nil
}

// validateNamespace requires a DNS-1123 label, the rule for namespace names.
func validateNamespace(ns string) error {
	if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
		return &ValidationError{Field: "namespace", Value: ns, Reason: strings.Join(errs, "; ")}
	}
	return nil
}

// validateSyncWave requires an integer; Argo CD sync waves may be negative.
func validateSyncWave(w string) error {
	if _, err := strconv.Atoi(w); err != nil {
		return &ValidationError{Field: "syncWave", Value: w, Reason: "must be an integer"}
	}
	return nil
}

// validateProject requires a name Argo CD can resolve to an AppProject.
func validateProject(p string) error {
	if errs := validation.IsDNS1123Subdomain(p); len(errs) > 0 {
		return &ValidationError{Field: "project", Value: p, Reason: strings.Join(errs, "; ")}
	}
	return nil
}

// validateValues requires the values override to be a single YAML mapping, the
// only shape Helm accepts for a values file.
func validateValues(v string) error {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(v), &m); err != nil {
		return &ValidationError{Field: "values", Value: firstLine(v), Reason: "must be a YAML mapping: " + err.Error()}
	}
	if m == nil {
		return &ValidationError{Field: "values", Value: firstLine(v), Reason: "must be a YAML mapping"}
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func orStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
