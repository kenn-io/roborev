package generated

//go:generate go run ../../../internal/daemon_client/openapi_generate -format yaml -o ../openapi.yaml
//go:generate oapi-codegen -config config.yaml ../openapi.yaml
