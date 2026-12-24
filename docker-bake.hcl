# Container image definition. Releases publish the oci-* targets as
# ghcr.io/kenn-io/roborev.
# VERSION is the release tag, such as v1.2.3, which `roborev version` prints
# like the release archives do. OCI_VERSION is the bare image version label.
# COMMIT is part of the shared release contract; roborev does not stamp it.
variable "VERSION" { default = "dev" }
variable "OCI_VERSION" { default = "dev" }
variable "COMMIT" { default = "unknown" }
variable "REVISION" { default = "unknown" }
variable "BUILD_DATE" { default = "" }
variable "OCI_OUTPUT_DIR" { default = "./dist" }

group "default" {
  targets = ["image"]
}

target "image" {
  context    = "."
  dockerfile = "docker/release/Dockerfile"

  args = {
    VERSION = VERSION
  }

  labels = {
    "org.opencontainers.image.created"  = BUILD_DATE
    "org.opencontainers.image.licenses" = "MIT"
    "org.opencontainers.image.revision" = REVISION
    "org.opencontainers.image.source"   = "https://github.com/kenn-io/roborev"
    "org.opencontainers.image.version"  = OCI_VERSION
  }
}

target "oci" {
  name     = "oci-${arch}"
  inherits = ["image"]
  matrix = {
    arch = ["amd64", "arm64"]
  }
  platforms = ["linux/${arch}"]
  output = [{
    type             = "oci"
    dest             = "${OCI_OUTPUT_DIR}/${arch}.oci.tar"
    "oci-mediatypes" = true
  }]
}
