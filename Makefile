.PHONY: proto test deps mocks
export GOPRIVATE=github.com/anyproto
export PATH:=$(CURDIR)/deps:$(PATH)

all:
	@set -e;
	@git config core.hooksPath .githooks;

comma := ,

PROTOC=protoc
PROTOC_GEN_GO=deps/protoc-gen-go
PROTOC_GEN_DRPC=deps/protoc-gen-go-drpc
PROTOC_GEN_VTPROTO=deps/protoc-gen-go-vtproto

define generate_proto
	@echo "Generating Protobuf for directory: $(1)"
	$(PROTOC) \
		--go_out=. --plugin protoc-gen-go="$(PROTOC_GEN_GO)" \
		--go-vtproto_out=. --plugin protoc-gen-go-vtproto="$(PROTOC_GEN_VTPROTO)" \
		--go-vtproto_opt=features=marshal+unmarshal+size \
		--proto_path=$(1) $(wildcard $(1)/*.proto)
endef

define generate_drpc
	@echo "Generating Protobuf for directory: $(1) $(which protoc-gen-go)"
	$(PROTOC) \
		--go_out=. --plugin protoc-gen-go=$$(which protoc-gen-go) \
		--plugin protoc-gen-go-drpc=$(PROTOC_GEN_DRPC) \
		--go_opt=$(1) \
		--go-vtproto_out=:. --plugin protoc-gen-go-vtproto=$(PROTOC_GEN_VTPROTO) \
		--go-vtproto_opt=features=marshal+unmarshal+size \
		--go-vtproto_opt=$(1) \
		--go-drpc_out=protolib=github.com/planetscale/vtprotobuf/codec/drpc:. $(wildcard $(2)/*.proto)
endef

proto:
	@echo 'Generating protobuf packages (Go)...'
	@$(eval P_ACL_RECORDS_PATH_PB := commonspace/object/acl/aclrecordproto)
	@$(eval P_ACL_RECORDS_PATH_PB := commonspace/object/acl/aclrecordproto)
	@$(eval P_TREE_CHANGES_PATH_PB := commonspace/object/tree/treechangeproto)
	@$(eval P_CRYPTO_PATH_PB := util/crypto/cryptoproto)
	@$(eval P_ACL_RECORDS := M$(P_ACL_RECORDS_PATH_PB)/protos/aclrecord.proto=github.com/anyproto/any-sync/$(P_ACL_RECORDS_PATH_PB))
	@$(eval P_TREE_CHANGES := M$(P_TREE_CHANGES_PATH_PB)/protos/treechange.proto=github.com/anyproto/any-sync/$(P_TREE_CHANGES_PATH_PB))
	@$(eval P_AUTH_PATH_PB := auth/authproto)
	@$(eval P_AUTH := M$(P_AUTH_PATH_PB)/protos/auth.proto=github.com/anyproto/any-sync/$(P_AUTH_PATH_PB))

	$(call generate_proto,$(P_ACL_RECORDS_PATH_PB)/protos)
	$(call generate_proto,$(P_TREE_CHANGES_PATH_PB)/protos)
	$(call generate_proto,$(P_CRYPTO_PATH_PB)/protos)
	$(eval PKGMAP := $$(P_TREE_CHANGES)$(comma)$$(P_ACL_RECORDS)$(comma)$$(P_AUTH))
	$(call generate_drpc,,$(P_AUTH_PATH_PB)/protos)
	$(call generate_drpc,$(PKGMAP),commonspace/spacesyncproto/protos)
	$(call generate_drpc,$(PKGMAP),commonspace/clientspaceproto/protos)
	$(call generate_drpc,$(PKGMAP),commonfile/fileproto/protos)
	$(call generate_drpc,,commonfile/fileproto/fileprotov2/protos)
	$(call generate_drpc,,commonfile/fileproto/filep2p/protos)
	$(call generate_drpc,$(PKGMAP),net/streampool/testservice/protos)
	$(call generate_drpc,$(PKGMAP),net/endtoendtest/testpeer/testproto/protos)


	$(call generate_drpc,,net/secureservice/handshake/handshakeproto/protos)
	$(call generate_drpc,,net/rpc/limiter/limiterproto/protos)
	$(call generate_drpc,,commonspace/pubsub/pubsubproto/protos)
	$(call generate_drpc,$(PKGMAP),coordinator/coordinatorproto/protos)
	$(call generate_drpc,,consensus/consensusproto/protos)
	$(call generate_drpc,,identityrepo/identityrepoproto/protos)
	$(call generate_drpc,,nameservice/nameserviceproto/protos)
	$(call generate_drpc,,paymentservice/paymentserviceproto/protos)


deps:
	go mod download
	@# pinned: a newer generator calls MarshalAppend, which the vtprotobuf codec does not have
	GOBIN=$(CURDIR)/deps go install storj.io/drpc/cmd/protoc-gen-go-drpc@v1.0.0
	go build -o deps google.golang.org/protobuf/cmd/protoc-gen-go
	go build -o deps github.com/planetscale/vtprotobuf/cmd/protoc-gen-go-vtproto
	go build -o deps go.uber.org/mock/mockgen

mocks:
	echo 'Generating mocks...'
	go generate ./...

test:
ifeq ($(shell go version | grep -c 'go1\.25'),1)
	GOEXPERIMENT=synctest go test ./... --cover
else
	go test ./... --cover
endif
