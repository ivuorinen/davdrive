{{ range . }}
================================================================================
{{ .Name }}
Licence: {{ .LicenseName }}{{ if ne .LicenseURL "Unknown" }}
Source:  {{ .LicenseURL }}{{ end }}{{ if eq .Name "github.com/willscott/go-nfs" }}
Note:    modified for davdrive; see third_party/go-nfs-UPSTREAM.md in its source.{{ end }}
--------------------------------------------------------------------------------
{{ .LicenseText }}
{{ end }}
