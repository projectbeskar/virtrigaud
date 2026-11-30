{{/*
Expand the name of the chart.
*/}}
{{- define "virtrigaud.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "virtrigaud.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "virtrigaud.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "virtrigaud.labels" -}}
helm.sh/chart: {{ include "virtrigaud.chart" . }}
{{ include "virtrigaud.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "virtrigaud.selectorLabels" -}}
app.kubernetes.io/name: {{ include "virtrigaud.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "virtrigaud.serviceAccountName" -}}
{{- if .Values.manager.serviceAccount.create }}
{{- default (include "virtrigaud.fullname" .) .Values.manager.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.manager.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Name of the dedicated, least-privilege ServiceAccount for a chart-templated
provider Deployment. Each provider gets its OWN token-less identity with NO
RoleBinding/ClusterRoleBinding — it never borrows the manager's SA (which holds
cluster-wide secrets access). Call with a dict:
  {{ include "virtrigaud.providerServiceAccountName" (dict "root" . "provider" "libvirt") }}
*/}}
{{- define "virtrigaud.providerServiceAccountName" -}}
{{- printf "%s-provider-%s" (include "virtrigaud.fullname" .root) .provider -}}
{{- end }}

{{/*
Create the name of the ClusterRole to use
*/}}
{{- define "virtrigaud.clusterRoleName" -}}
{{- if eq .Values.rbac.scope "cluster" }}
{{- include "virtrigaud.fullname" . }}-manager
{{- else }}
{{- include "virtrigaud.fullname" . }}-manager-{{ .Release.Namespace }}
{{- end }}
{{- end }}

{{/*
Create the name of the ClusterRoleBinding to use
*/}}
{{- define "virtrigaud.clusterRoleBindingName" -}}
{{- if eq .Values.rbac.scope "cluster" }}
{{- include "virtrigaud.fullname" . }}-manager
{{- else }}
{{- include "virtrigaud.fullname" . }}-manager-{{ .Release.Namespace }}
{{- end }}
{{- end }}

{{/*
Pod security labels for Pod Security Standards
*/}}
{{- define "virtrigaud.podSecurityLabels" -}}
{{- if eq .Values.security.podSecurityProfile "strict" }}
pod-security.kubernetes.io/enforce: strict
pod-security.kubernetes.io/audit: strict
pod-security.kubernetes.io/warn: strict
{{- else if eq .Values.security.podSecurityProfile "baseline" }}
pod-security.kubernetes.io/enforce: baseline
pod-security.kubernetes.io/audit: baseline
pod-security.kubernetes.io/warn: baseline
{{- else if eq .Values.security.podSecurityProfile "privileged" }}
pod-security.kubernetes.io/enforce: privileged
pod-security.kubernetes.io/audit: privileged
pod-security.kubernetes.io/warn: privileged
{{- end }}
{{- end }}

{{/*
Generate certificates for provider gRPC
*/}}
{{- define "virtrigaud.providerCerts" -}}
{{- if eq .Values.security.tls.source "self-signed" }}
{{- $ca := genCA "virtrigaud-provider-ca" 3650 }}
{{- $cert := genSignedCert "virtrigaud-provider" nil (list "localhost" "127.0.0.1") 3650 $ca }}
tls.crt: {{ $cert.Cert | b64enc }}
tls.key: {{ $cert.Key | b64enc }}
ca.crt: {{ $ca.Cert | b64enc }}
{{- end }}
{{- end }}

{{/*
Provider mTLS env vars (ADR-0003 v0.3.7 PR-3).

Renders the VIRTRIGAUD_PROVIDER_* env entries for a chart-templated
provider Deployment based on .Values.providerTLS. Emits nothing unless
either a Secret is referenced or the insecure escape hatch is set, so the
caller can include it unconditionally without producing an empty `env:`.

  - secretName set        → VIRTRIGAUD_PROVIDER_ALLOWED_SANS (if any).
                            TLS is mandatory by virtue of the mounted
                            cert files; no insecure var is rendered.
  - secretName empty +
    insecure=true         → VIRTRIGAUD_PROVIDER_INSECURE=true.
  - secretName empty +
    insecure=false        → nothing (provider hard-exits — secure default).

Include with the env-item indentation of the call site, e.g.
  {{- include "virtrigaud.providerTLSEnv" . | nindent 8 }}
*/}}
{{- define "virtrigaud.providerTLSEnv" -}}
{{- if .Values.providerTLS.secretName }}
{{- with .Values.providerTLS.allowedSANs }}
- name: VIRTRIGAUD_PROVIDER_ALLOWED_SANS
  value: {{ join "," . | quote }}
{{- end }}
{{- else if .Values.providerTLS.insecure }}
- name: VIRTRIGAUD_PROVIDER_INSECURE
  value: "true"
{{- end }}
{{- end }}

{{/*
Provider mTLS volumeMount (ADR-0003 v0.3.7 PR-3).

Renders the read-only mount of the TLS Secret at /etc/virtrigaud/tls
(the canonical path the SDK's ResolveTLSAndAuth reads). Emits nothing
when no Secret is referenced.
*/}}
{{- define "virtrigaud.providerTLSVolumeMount" -}}
{{- if .Values.providerTLS.secretName }}
- name: provider-tls
  mountPath: /etc/virtrigaud/tls
  readOnly: true
{{- end }}
{{- end }}

{{/*
Provider mTLS volume (ADR-0003 v0.3.7 PR-3).

Renders the Secret volume sourcing the externally-provisioned TLS
material. Emits nothing when no Secret is referenced.
*/}}
{{- define "virtrigaud.providerTLSVolume" -}}
{{- if .Values.providerTLS.secretName }}
- name: provider-tls
  secret:
    secretName: {{ .Values.providerTLS.secretName }}
{{- end }}
{{- end }}

{{/*
Generate network policy peer selectors
*/}}
{{- define "virtrigaud.networkPolicyPeerSelectors" -}}
- podSelector:
    matchLabels:
      {{- include "virtrigaud.selectorLabels" . | nindent 6 }}
{{- end }}

{{/*
DNS egress rule shared by the manager and provider NetworkPolicies (single
source of truth so the two copies can't diverge). Allows UDP+TCP 53 to
kube-dns/CoreDNS via the configured namespace+pod selectors, plus any
dnsEgressCIDRs as ipBlock peers (for NodeLocal DNSCache, whose node-local
link-local resolver IP a selector cannot match). Call with the root context and
the egress-list indentation of the call site, e.g.
  {{ include "virtrigaud.dnsEgressRule" . | nindent 4 }}
*/}}
{{- define "virtrigaud.dnsEgressRule" -}}
{{- $np := .Values.networkPolicy -}}
- to:
    - namespaceSelector:
        {{- toYaml $np.dnsNamespaceSelector | nindent 8 }}
      podSelector:
        {{- toYaml $np.dnsPodSelector | nindent 8 }}
    {{- range $np.dnsEgressCIDRs }}
    - ipBlock:
        cidr: {{ . }}
    {{- end }}
  ports:
    - protocol: UDP
      port: 53
    - protocol: TCP
      port: 53
{{- end }}

{{/*
Manager service name
*/}}
{{- define "virtrigaud.managerServiceName" -}}
{{- include "virtrigaud.fullname" . }}-manager
{{- end }}

{{/*
Webhook service name
*/}}
{{- define "virtrigaud.webhookServiceName" -}}
{{- include "virtrigaud.fullname" . }}-webhook
{{- end }}

{{/*
Provider service name
*/}}
{{- define "virtrigaud.providerServiceName" -}}
{{- printf "%s-provider-%s" (include "virtrigaud.fullname" .) .provider }}
{{- end }}

{{/*
Prometheus ServiceMonitor labels
*/}}
{{- define "virtrigaud.serviceMonitorLabels" -}}
{{- with .Values.observability.prometheus.serviceMonitor.labels }}
{{- toYaml . }}
{{- end }}
{{- end }}

{{/*
Prometheus PrometheusRule labels
*/}}
{{- define "virtrigaud.prometheusRuleLabels" -}}
{{- with .Values.observability.prometheus.prometheusRule.labels }}
{{- toYaml . }}
{{- end }}
{{- end }}

{{/*
Grafana dashboard labels
*/}}
{{- define "virtrigaud.grafanaDashboardLabels" -}}
{{- with .Values.observability.grafana.dashboards.labels }}
{{- toYaml . }}
{{- end }}
{{- end }}

{{/*
Validates manager.maxDiskSize (the manager's --max-disk-size) and returns it as
a string: "" (unset, as in an older values file under --reuse-values) or a
quantity with a unit of at least G (such as 500Gi or 2Ti). A missing unit
("500" is 500 bytes), a smaller unit, zero or "none" fails the render: the
manager would refuse to start with it. So does a value below 1Gi (e.g. "1G"
or "0.5Gi"), which the manager refuses too. Takes the root context.
*/}}
{{- define "virtrigaud.maxDiskSizeValue" -}}
{{- $v := "" -}}
{{- if and .Values.manager (not (kindIs "invalid" .Values.manager.maxDiskSize)) -}}
{{- $v = toString .Values.manager.maxDiskSize -}}
{{- end -}}
{{- if ne $v "" -}}
{{- if or (not (regexMatch "^[0-9]+(\\.[0-9]+)?(Gi|Ti|Pi|Ei|G|T|P|E)$" $v)) (regexMatch "^0+(\\.0+)?[A-Za-z]*$" $v) -}}
{{- fail (printf "manager.maxDiskSize: invalid disk-size limit %q; use a quantity of at least 1Gi such as 500Gi or 2Ti, or leave it empty for no limit" $v) -}}
{{- end -}}
{{- /* Below 1Gi is possible only with a G or Gi unit: refuse it here, as the
       manager does (it would otherwise crash-loop, and with failurePolicy
       Fail block VM and VMClass writes). 1Gi is 1.073741824G. */ -}}
{{- $num := regexFind "^[0-9]+(\\.[0-9]+)?" $v -}}
{{- $unit := trimPrefix $num $v -}}
{{- if or (and (eq $unit "Gi") (lt (float64 $num) 1.0)) (and (eq $unit "G") (lt (float64 $num) 1.073741824)) -}}
{{- fail (printf "manager.maxDiskSize: invalid disk-size limit %q; it must be at least 1Gi (1Gi is about 1.074G)" $v) -}}
{{- end -}}
{{- /* At most 64Pi (the manager refuses more): 64Pi in each unit. */ -}}
{{- $max := dict "Gi" 67108864.0 "G" 72057594.037927936 "Ti" 65536.0 "T" 72057.594037927936 "Pi" 64.0 "P" 72.057594037927936 "Ei" 0.0625 "E" 0.072057594037927936 -}}
{{- if gt (float64 $num) (get $max $unit) -}}
{{- fail (printf "manager.maxDiskSize: invalid disk-size limit %q; it must be at most 64Pi" $v) -}}
{{- end -}}
{{- /* A whole number of bytes, as the manager requires ("1.1Gi" is not). */ -}}
{{- $unitBytes := dict "Gi" 1073741824.0 "G" 1000000000.0 "Ti" 1099511627776.0 "T" 1000000000000.0 "Pi" 1125899906842624.0 "P" 1000000000000000.0 "Ei" 1152921504606846976.0 "E" 1000000000000000000.0 -}}
{{- $bytes := mulf (float64 $num) (get $unitBytes $unit) -}}
{{- if ne $bytes (floor $bytes) -}}
{{- fail (printf "manager.maxDiskSize: invalid disk-size limit %q; it must be a whole number of bytes (1.1Gi is not; 1.5Gi is)" $v) -}}
{{- end -}}
{{- end -}}
{{- $v -}}
{{- end }}

{{/*
Validates a client rate-limit setting (manager.clientQPS or
manager.clientBurst, the manager's --client-qps / --client-burst) and returns
it as a string: "" (unset or empty, as in an older values file under
--reuse-values, so the manager's defaults apply) or a positive number (a
positive whole number when "whole" is true). Anything else, zero or a
negative value fails the render: the manager would refuse to start with it.
Takes a dict with "value", "name" (the values key, for the error message) and
"whole".
*/}}
{{- define "virtrigaud.clientRateLimitValue" -}}
{{- $v := "" -}}
{{- if kindIs "bool" .value -}}
{{- fail (printf "%s: invalid client rate limit %v; use a positive number, or leave it empty for the manager's default" .name .value) -}}
{{- else if or (kindIs "float64" .value) (kindIs "int" .value) (kindIs "int64" .value) -}}
{{- if and .whole (ne (float64 .value) (floor (float64 .value))) -}}
{{- fail (printf "%s: invalid client rate limit %v; it must be a positive whole number" .name .value) -}}
{{- end -}}
{{- if .whole -}}
{{- $v = printf "%d" (int64 .value) -}}
{{- else -}}
{{- $v = toString .value -}}
{{- end -}}
{{- else if not (kindIs "invalid" .value) -}}
{{- $v = toString .value -}}
{{- end -}}
{{- if ne $v "" -}}
{{- $pattern := ternary "^[0-9]+$" "^[0-9]+(\\.[0-9]+)?([eE][+-]?[0-9]+)?$" .whole -}}
{{- if or (not (regexMatch $pattern $v)) (le (float64 $v) 0.0) -}}
{{- fail (printf "%s: invalid client rate limit %q; it must be a positive %s, or empty for the manager's default" .name $v (ternary "whole number" "number" .whole)) -}}
{{- end -}}
{{- end -}}
{{- $v -}}
{{- end }}

{{/*
Validates a /tmp sizeLimit setting and returns it as a string: "" (unset, as in
an older values file under --reuse-values), "none", or a positive resource
quantity such as 20Gi. Anything else fails the render, so a typo never reaches
the API server (or the manager, which would refuse to start). Takes a dict with
"value" and "name" (the values key, for the error message).
*/}}
{{- define "virtrigaud.tmpSizeLimitValue" -}}
{{- $v := "" -}}
{{- if not (kindIs "invalid" .value) -}}
{{- $v = toString .value -}}
{{- end -}}
{{- if and (ne $v "") (ne $v "none") -}}
{{- if or (not (regexMatch "^[0-9]+(\\.[0-9]+)?(Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E)?$" $v)) (regexMatch "^0+(\\.0+)?[A-Za-z]*$" $v) -}}
{{- fail (printf "%s: invalid /tmp sizeLimit %q; use a positive quantity such as 20Gi, \"none\", or leave it empty" .name $v) -}}
{{- end -}}
{{- end -}}
{{- $v -}}
{{- end }}

{{/*
The emptyDir source of a writable /tmp volume, in flow style: {} when the
sizeLimit is empty, unset or "none", else {sizeLimit: "<limit>"}. Takes a dict
with "value" and "name" (see virtrigaud.tmpSizeLimitValue).
*/}}
{{- define "virtrigaud.tmpEmptyDir" -}}
{{- $v := include "virtrigaud.tmpSizeLimitValue" . -}}
{{- if and $v (ne $v "none") -}}
{sizeLimit: {{ $v | quote }}}
{{- else -}}
{}
{{- end -}}
{{- end }}

{{/*
Returns the scope of the manager's Secret grant (rbac.secrets.scope):
"cluster" (the default, also for an older values file under --reuse-values
that has no rbac.secrets) or "namespaced". Any other value fails the render.
See docs/manager-secret-access.md.
*/}}
{{- define "virtrigaud.secretsScope" -}}
{{- $scope := (dig "secrets" "scope" "cluster" (.Values.rbac | default dict)) | default "cluster" -}}
{{- if not (has $scope (list "cluster" "namespaced")) -}}
{{- fail (printf "rbac.secrets.scope: invalid value %q; use cluster or namespaced" $scope) -}}
{{- end -}}
{{- $scope -}}
{{- end }}

{{/*
Validates a list of namespace names for the namespaced Secret grant and returns
it sorted, without duplicates, comma-joined. Takes a dict with "value" (the
list) and "name" (the values key, for the error message).
*/}}
{{- define "virtrigaud.secretNamespaceList" -}}
{{- $out := list -}}
{{- range (.value | default list) -}}
{{- $ns := toString . -}}
{{- if or (gt (len $ns) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $ns)) -}}
{{- fail (printf "%s: %q is not a namespace name" $.name $ns) -}}
{{- end -}}
{{- $out = append $out $ns -}}
{{- end -}}
{{- $out | uniq | sortAlpha | join "," -}}
{{- end }}

{{/*
Returns the comma-joined namespaces where the manager reads and writes Secrets
with rbac.secrets.scope=namespaced: rbac.secrets.providerNamespaces (the
namespaces of the Provider objects). Fails the render when the list is empty.
*/}}
{{- define "virtrigaud.secretProviderNamespaces" -}}
{{- $secrets := (dig "secrets" dict (.Values.rbac | default dict)) | default dict -}}
{{- $joined := include "virtrigaud.secretNamespaceList" (dict "value" $secrets.providerNamespaces "name" "rbac.secrets.providerNamespaces") -}}
{{- if eq $joined "" -}}
{{- fail "rbac.secrets.providerNamespaces must list the namespaces of the Provider objects when rbac.secrets.scope is namespaced" -}}
{{- end -}}
{{- $joined -}}
{{- end }}

{{/*
Returns the comma-joined namespaces of the manager's Secret informer with
rbac.secrets.scope=namespaced (--secret-cache-namespaces): the Provider
namespaces, plus the per-host agent enrolment namespace when that experimental
feature is enabled (its pins Secrets are read through the cache). The Secret
verbs in the enrolment namespace come from that feature's own Role, never from
manager-secrets-rbac.yaml.
*/}}
{{- define "virtrigaud.secretCacheNamespaces" -}}
{{- $list := splitList "," (include "virtrigaud.secretProviderNamespaces" .) -}}
{{- $he := (dig "hostEnrolment" dict (.Values.experimental | default dict)) | default dict -}}
{{- if and $he.enabled $he.namespace -}}
{{- $list = append $list (include "virtrigaud.secretNamespaceList" (dict "value" (list $he.namespace) "name" "experimental.hostEnrolment.namespace")) -}}
{{- end -}}
{{- $list | uniq | sortAlpha | join "," -}}
{{- end }}

{{/*
Returns the comma-joined namespaces where the manager only reads Secrets (get)
with rbac.secrets.scope=namespaced: rbac.secrets.workloadNamespaces (the
namespaces of VirtualMachines with a cloud-init Secret reference and of
VMMigrations with S3 storage), less those already in the Provider list.
*/}}
{{- define "virtrigaud.secretWorkloadNamespaces" -}}
{{- $secrets := (dig "secrets" dict (.Values.rbac | default dict)) | default dict -}}
{{- $providers := splitList "," (include "virtrigaud.secretProviderNamespaces" .) -}}
{{- $out := list -}}
{{- range splitList "," (include "virtrigaud.secretNamespaceList" (dict "value" $secrets.workloadNamespaces "name" "rbac.secrets.workloadNamespaces")) -}}
{{- if and . (not (has . $providers)) -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- $out | join "," -}}
{{- end }}

{{/*
Returns the name of the host ledger key Secret
(experimental.hostEnrolment.ledgerKeySecret, development builds only), or ""
when none is set. It is mounted into the manager pod alone. Rendering fails
when it is set without experimental.hostEnrolment.enabled, when it is not a
Secret name, when the release namespace (where the Secret lives) is the
enrolment namespace (whose Role lets the manager read and write every Secret
there), or when it is listed in rbac.secrets.providerNamespaces or
workloadNamespaces: those declare namespaces whose Secrets other principals
write and read, and the tag key must stay readable by the manager's pod
alone, never through the API.
*/}}
{{- define "virtrigaud.hostLedgerKeySecret" -}}
{{- $he := (dig "hostEnrolment" dict (.Values.experimental | default dict)) | default dict -}}
{{- with $he.ledgerKeySecret -}}
{{- if not $he.enabled -}}
{{- fail "experimental.hostEnrolment.ledgerKeySecret needs experimental.hostEnrolment.enabled=true: the host ledger keys are used only with per-host agent enrolment" -}}
{{- end -}}
{{- $name := toString . -}}
{{- if or (gt (len $name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $name)) -}}
{{- fail (printf "experimental.hostEnrolment.ledgerKeySecret: %q is not a Secret name" $name) -}}
{{- end -}}
{{- if eq (toString $he.namespace) $.Release.Namespace -}}
{{- fail (printf "experimental.hostEnrolment.ledgerKeySecret: the enrolment namespace %q is the release namespace, where the key Secret lives; the enrolment Role would let the manager read and change it through the API. Install the chart in another namespace than the enrolment namespace" $.Release.Namespace) -}}
{{- end -}}
{{- $secrets := (dig "secrets" dict ($.Values.rbac | default dict)) | default dict -}}
{{- $granted := concat (splitList "," (include "virtrigaud.secretProviderNamespaces" $)) (splitList "," (include "virtrigaud.secretNamespaceList" (dict "value" $secrets.workloadNamespaces "name" "rbac.secrets.workloadNamespaces"))) -}}
{{- if has $.Release.Namespace $granted -}}
{{- fail (printf "experimental.hostEnrolment.ledgerKeySecret: the release namespace %q is listed in rbac.secrets.providerNamespaces or workloadNamespaces; keep the host ledger key Secret in a namespace whose Secrets no one but the manager uses" $.Release.Namespace) -}}
{{- end -}}
{{- $name -}}
{{- end -}}
{{- end }}

{{/*
Development builds only. Validates experimental.authorityCustody and returns
"true" when it is enabled, "" otherwise. The custody key Secret holds the
generation issuer keys: it is mounted into the authority signer sidecar alone,
and the render fails wherever the chart would let the manager read Secrets in
the release namespace (the cluster Secret scope, the release namespace listed
in rbac.secrets.providerNamespaces or workloadNamespaces, or an
rbac.additionalRules entry covering Secrets).
*/}}
{{- define "virtrigaud.authorityCustody" -}}
{{- $ac := (dig "authorityCustody" dict (.Values.experimental | default dict)) | default dict -}}
{{- if $ac.enabled -}}
{{- if not $ac.developmentBuild -}}
{{- fail "experimental.authorityCustody.enabled needs experimental.authorityCustody.developmentBuild=true: the custody signer works only with development builds of the manager and of the sidecar (built with the virtrigaud_dev tag); a release manager refuses its flags" -}}
{{- end -}}
{{- $image := $ac.image | default dict -}}
{{- if not $image.repository -}}
{{- fail "experimental.authorityCustody.image.repository is required: an image holding /vrtg-authority-signer built with the virtrigaud_dev tag" -}}
{{- end -}}
{{- if not $image.tag -}}
{{- fail "experimental.authorityCustody.image.tag is required" -}}
{{- end -}}
{{- $nameRE := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" -}}
{{- range $key := list "keySecret" "intentKeySecret" -}}
{{- $v := toString (index $ac $key | default "") -}}
{{- if or (eq $v "") (gt (len $v) 253) (not (regexMatch $nameRE $v)) -}}
{{- fail (printf "experimental.authorityCustody.%s: %q is not a Secret name (it is required)" $key $v) -}}
{{- end -}}
{{- end -}}
{{- if eq (toString $ac.keySecret) (toString $ac.intentKeySecret) -}}
{{- fail "experimental.authorityCustody.keySecret and intentKeySecret must be different Secrets: the issuer keys go to the sidecar only, the intent key to the manager only" -}}
{{- end -}}
{{- $he := (dig "hostEnrolment" dict (.Values.experimental | default dict)) | default dict -}}
{{- if and $he.ledgerKeySecret (eq (toString $he.ledgerKeySecret) (toString $ac.keySecret)) -}}
{{- fail "experimental.authorityCustody.keySecret must not be the host ledger key Secret, which is mounted into the manager" -}}
{{- end -}}
{{- if ne (include "virtrigaud.secretsScope" .) "namespaced" -}}
{{- fail "experimental.authorityCustody.enabled needs rbac.secrets.scope=namespaced: with the cluster scope the manager can read every Secret in the cluster, including the custody key Secret (see docs/manager-secret-access.md)" -}}
{{- end -}}
{{- $secrets := (dig "secrets" dict (.Values.rbac | default dict)) | default dict -}}
{{- $granted := concat (splitList "," (include "virtrigaud.secretProviderNamespaces" .)) (splitList "," (include "virtrigaud.secretNamespaceList" (dict "value" $secrets.workloadNamespaces "name" "rbac.secrets.workloadNamespaces"))) -}}
{{- if has .Release.Namespace $granted -}}
{{- fail (printf "experimental.authorityCustody: the release namespace %q is listed in rbac.secrets.providerNamespaces or workloadNamespaces, so the manager could read the custody key Secret; keep it in a namespace whose Secrets no one but the sidecar uses" .Release.Namespace) -}}
{{- end -}}
{{- range $i, $rule := (.Values.rbac.additionalRules | default list) -}}
{{- if not (kindIs "map" $rule) -}}
{{- fail (printf "rbac.additionalRules[%d] must be a rule; it cannot be checked for Secret access, which experimental.authorityCustody.enabled requires" $i) -}}
{{- end -}}
{{- $groups := $rule.apiGroups | default list -}}
{{- $resources := $rule.resources | default list -}}
{{- if not (and (kindIs "slice" $groups) (kindIs "slice" $resources)) -}}
{{- fail (printf "rbac.additionalRules[%d]: apiGroups and resources must be lists of strings; they cannot be checked for Secret access, which experimental.authorityCustody.enabled requires" $i) -}}
{{- end -}}
{{- if and (or (has "" $groups) (has "*" $groups)) (or (has "secrets" $resources) (has "*" $resources)) -}}
{{- fail (printf "rbac.additionalRules[%d] grants Secret access in the core API group; it cannot be used with experimental.authorityCustody.enabled: the custody key Secret must not be readable by the manager" $i) -}}
{{- end -}}
{{- end -}}
{{- $managerUID := (.Values.manager.securityContext | default dict).runAsUser | default (.Values.manager.podSecurityContext | default dict).runAsUser -}}
{{- if not $managerUID -}}
{{- fail "experimental.authorityCustody needs manager.securityContext.runAsUser (or podSecurityContext.runAsUser): the sidecar accepts connections from the manager's user only" -}}
{{- end -}}
{{- if not $ac.runAsUser -}}
{{- fail "experimental.authorityCustody.runAsUser is required" -}}
{{- end -}}
{{- if eq (int64 $managerUID) (int64 $ac.runAsUser) -}}
{{- fail "experimental.authorityCustody.runAsUser must differ from the manager's user: the sidecar runs as its own user" -}}
{{- end -}}
true
{{- end -}}
{{- end }}

{{/*
External authority log of the fencing authority (development builds only).
Validates experimental.fencing.authorityLog and renders "true" when it is
enabled. Enabling it starts the manager with --dev-fencing-authority and the
log flags, so it needs experimental.fencing.enabled (the authority objects'
RBAC and admission policy) and experimental.authorityCustody.enabled (the
signer whose generation issuer signs the log's records). The S3 credentials
Secret, when named, is mounted into the manager container only.
*/}}
{{- define "virtrigaud.authorityLog" -}}
{{- $f := ((.Values.experimental | default dict).fencing | default dict) -}}
{{- $al := ($f.authorityLog | default dict) -}}
{{- if $al.enabled -}}
{{- if not $f.enabled -}}
{{- fail "experimental.fencing.authorityLog.enabled needs experimental.fencing.enabled=true: the authority objects' RBAC and admission policy" -}}
{{- end -}}
{{- if not (include "virtrigaud.authorityCustody" .) -}}
{{- fail "experimental.fencing.authorityLog.enabled needs experimental.authorityCustody.enabled=true: the generation issuer that signs the log's records" -}}
{{- end -}}
{{- $bucket := toString ($al.bucket | default "") -}}
{{- if not (regexMatch "^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$" $bucket) -}}
{{- fail (printf "experimental.fencing.authorityLog.bucket: %q is not an S3 bucket name (it is required)" $bucket) -}}
{{- end -}}
{{- $prefix := toString ($al.prefix | default "virtrigaud-authority-log") -}}
{{- if or (hasPrefix "/" $prefix) (hasSuffix "/" $prefix) (not (regexMatch "^[A-Za-z0-9!_.*'()/-]+$" $prefix)) -}}
{{- fail (printf "experimental.fencing.authorityLog.prefix: %q must be a key prefix without a leading or trailing slash" $prefix) -}}
{{- end -}}
{{- $endpoint := toString ($al.endpoint | default "") -}}
{{- if and $endpoint (not (regexMatch "^https?://[^/?#@ ]+/?$" $endpoint)) -}}
{{- fail "experimental.fencing.authorityLog.endpoint must be a plain http:// or https:// URL with no path" -}}
{{- end -}}
{{- $region := toString ($al.region | default "") -}}
{{- if and $region (not (regexMatch "^[a-z0-9][a-z0-9-]{0,62}$" $region)) -}}
{{- fail (printf "experimental.fencing.authorityLog.region: %q is not a region name" $region) -}}
{{- end -}}
{{- $retention := toString ($al.retention | default "") -}}
{{- if and $retention (not (regexMatch "^[0-9]+h$" $retention)) -}}
{{- fail (printf "experimental.fencing.authorityLog.retention: %q must be a whole number of hours, such as 17568h (at least 8784h)" $retention) -}}
{{- end -}}
{{- if and $retention (lt (atoi (trimSuffix "h" $retention)) 8784) -}}
{{- fail (printf "experimental.fencing.authorityLog.retention: %q is below the minimum 8784h" $retention) -}}
{{- end -}}
{{- $cs := toString ($al.credentialsSecret | default "") -}}
{{- if $cs -}}
{{- if or (gt (len $cs) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $cs)) -}}
{{- fail (printf "experimental.fencing.authorityLog.credentialsSecret: %q is not a Secret name" $cs) -}}
{{- end -}}
{{- $ac := (dig "authorityCustody" dict (.Values.experimental | default dict)) | default dict -}}
{{- if or (eq $cs (toString $ac.keySecret)) (eq $cs (toString $ac.intentKeySecret)) -}}
{{- fail "experimental.fencing.authorityLog.credentialsSecret must be its own Secret, not a custody Secret" -}}
{{- end -}}
{{- end -}}
true
{{- end -}}
{{- end -}}
