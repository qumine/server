{{/* Select the runtime family, not a whitelist of game versions. The
     agent checks the actual upstream metadata before preparing a world.
     Keep in sync with runtimev1.Software.JavaMajor. */}}
{{- define "qumine-server.runtime" -}}
{{- $game := toString .Values.version }}
{{- $sw := .Values.software }}
{{- $pin := index (.Files.Get "versions.json" | fromJson) (printf "%s:%s" (lower $sw) $game) }}
{{- if not (regexMatch "^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$" $game) }}{{ fail "Use an exact game version" }}{{ end }}
{{- if has $sw (list "Bedrock" "Pumpkin") -}}
  {{- if and (ne $sw "Pumpkin") (not $pin) (not .Values.image.tag) }}{{ fail "This native version requires a verified platform pin" }}{{ end -}}
  native
{{- else if contains "lwjgl3ify" (lower (toString .Values.loaderVersion)) -}}
  {{- if or (ne $sw "Forge") (ne $game "1.7.10") (not (regexMatch "^(0|[1-9][0-9]{0,5})([.](0|[1-9][0-9]{0,5})){2,3}[+]lwjgl3ify([.](0|[1-9][0-9]{0,5})){3}$" (toString .Values.loaderVersion))) }}{{ fail "lwjgl3ify needs Forge for Minecraft 1.7.10 and a loaderVersion such as 10.13.4.1614+lwjgl3ify.3.1.0" }}{{ end -}}
  java21
{{- else if $pin -}}
  {{- printf "java%d" (int $pin.javaMajor) -}}
{{- else if regexMatch "^1[.][0-9]+([.][0-9]+)?$" $game -}}
  {{- $parts := splitList "." $game }}
  {{- $minor := int (index $parts 1) }}
  {{- $patch := 0 }}{{ if eq (len $parts) 3 }}{{ $patch = int (index $parts 2) }}{{ end }}
  {{- if lt $minor 3 }}{{ fail "Java server support starts at Minecraft 1.3.1" }}
  {{- else if and (le $minor 16) (eq $sw "Forge") }}java8
  {{- else if and (le $minor 16) (has $sw (list "Paper" "Purpur" "Leaf" "Folia")) }}java11
  {{- else if or (lt $minor 20) (and (eq $minor 20) (lt $patch 5)) }}java17
  {{- else }}java21
  {{- end -}}
{{- else if or (regexMatch "^[2-9][0-9]+[.][0-9]+([.][0-9]+)?$" $game) .Values.image.tag -}}
  java25
{{- else -}}
  {{- fail "Use an exact Minecraft release, or select the image tag explicitly for another version" -}}
{{- end -}}
{{- end -}}

{{- define "qumine-server.image" -}}
{{- $runtime := include "qumine-server.runtime" . | trim }}
{{- $tag := default (printf "%s-v%s" $runtime .Chart.AppVersion) .Values.image.tag }}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}

{{- define "qumine-server.source" -}}
{{- if not (kindIs "map" .) }}{{ fail "A pack must specify url and checksum" }}{{ end }}
{{- if not (and (kindIs "string" .url) (regexMatch "^https://[^/?#@[:space:]]+(/[^[:space:]]*)?$" .url)) }}{{ fail "Pack url must be HTTPS without credentials" }}{{ end }}
{{- include "qumine-server.checksum" . }}
{{- end -}}

{{- define "qumine-server.checksum" -}}
{{- if not (and (kindIs "string" .checksum) (regexMatch "^(sha256:[0-9a-f]{64}|sha512:[0-9a-f]{128})$" .checksum)) }}{{ fail "Pack checksum must be sha256: or sha512: followed by its lowercase hex digest" }}{{ end }}
{{- end -}}

{{/* The cache that target asks first: none where a strict proxy is set, or where
     downloadMirrors has an empty entry for a direct download. */}}
{{- define "qumine-server.downloadCache" -}}
{{- $url := .Values.downloadCache -}}
{{- if and $url (not (regexMatch "^https?://[^/?#@[:space:]]+(/[^?#[:space:]]*)?$" (toString $url))) -}}
  {{- fail "downloadCache must be an HTTP(S) URL without credentials, query or fragment" -}}
{{- end -}}
{{- if and (not (hasKey (.Values.downloadMirrors | default dict) .target)) (not .Values.downloadProxy) -}}
{{- $url -}}
{{- end -}}
{{- end -}}

{{/* Both preflight and startup must use the same mirror. */}}
{{- define "qumine-server.downloadProxy" -}}
{{- include "qumine-server.proxyFor" (dict "Values" .Values "target" .Values.software) -}}
{{- end -}}

{{- define "qumine-server.proxyFor" -}}
{{- $url := .Values.downloadProxy -}}
{{- range $software, $base := .Values.downloadMirrors -}}
  {{- if not (has $software (list "Vanilla" "Paper" "Purpur" "Folia" "Leaf" "Fabric" "Quilt" "Forge" "NeoForge" "Pumpkin" "Bedrock" "Geyser")) -}}
    {{- fail (printf "Unknown downloadMirrors key %s" $software) -}}
  {{- end -}}
  {{- if not (kindIs "string" $base) }}{{ fail "downloadMirrors values must be URL strings" }}{{ end -}}
  {{- if eq $.target $software }}{{ $url = $base }}{{ end -}}
{{- end -}}
{{- if and $url (not (regexMatch "^https?://[^/?#@[:space:]]+(/[^?#[:space:]]*)?$" $url)) -}}
  {{- fail "Use an HTTP(S) mirror URL without credentials, query or fragment" -}}
{{- end -}}
{{- $url -}}
{{- end -}}
