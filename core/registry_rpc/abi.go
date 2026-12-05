package registry_rpc

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/towns-protocol/towns/core/contracts/river"
)

// RegistryError constants matching packages/contracts/src/river/registry/libraries/RegistryErrors.sol.
const (
	ErrAlreadyExists       = "ALREADY_EXISTS"
	ErrOperatorNotFound    = "OPERATOR_NOT_FOUND"
	ErrNodeNotFound        = "NODE_NOT_FOUND"
	ErrNotFound            = "NOT_FOUND"
	ErrOutOfBounds         = "OUT_OF_BOUNDS"
	ErrBadArg              = "BAD_ARG"
	ErrBadAuth             = "BAD_AUTH"
	ErrInvalidStreamID     = "INVALID_STREAM_ID"
	ErrStreamSealed        = "STREAM_SEALED"
	ErrNodeStateNotAllowed = "NODE_STATE_NOT_ALLOWED"
)

// RevertError represents a Solidity Error(string) revert that must be returned
// as JSON-RPC error code 3 with standard ABI-encoded 0x08c379a0 data.
type RevertError struct {
	Reason string
}

func (e *RevertError) Error() string {
	return "execution reverted: " + e.Reason
}

func (e *RevertError) DataHex() string {
	return "0x" + hex.EncodeToString(EncodeRevertString(e.Reason))
}

var (
	errorStringSelector = crypto.Keccak256([]byte("Error(string)"))[:4]
	stringArg           = abi.Arguments{{Type: mustABIType("string", "")}}
	bytes32Arg          = mustABIType("bytes32", "")
	uint8Arg            = mustABIType("uint8", "")
	uint64Arg           = mustABIType("uint64", "")
	boolArg             = mustABIType("bool", "")
	bytesArg            = mustABIType("bytes", "")
	addressArg          = mustABIType("address", "")

	streamABIType = mustTupleABIType([]abi.ArgumentMarshaling{
		{Name: "lastMiniblockHash", Type: "bytes32"},
		{Name: "lastMiniblockNum", Type: "uint64"},
		{Name: "reserved0", Type: "uint64"},
		{Name: "flags", Type: "uint64"},
		{Name: "nodes", Type: "address[]"},
	})

	setMiniblockSliceABIType = mustTupleSliceABIType([]abi.ArgumentMarshaling{
		{Name: "streamId", Type: "bytes32"},
		{Name: "prevMiniBlockHash", Type: "bytes32"},
		{Name: "lastMiniblockHash", Type: "bytes32"},
		{Name: "lastMiniblockNum", Type: "uint64"},
		{Name: "isSealed", Type: "bool"},
	})

	streamIdAndStreamArgs = abi.Arguments{
		{Type: bytes32Arg},
		{Type: streamABIType},
	}

	setMiniblockSliceArgs = abi.Arguments{
		{Type: setMiniblockSliceABIType},
	}

	ownableABI = mustParseABI(`[{"type":"function","name":"owner","inputs":[],"outputs":[{"name":"","type":"address"}],"stateMutability":"view"}]`)
)

func mustABIType(t, internal string) abi.Type {
	typ, err := abi.NewType(t, internal, nil)
	if err != nil {
		panic(err)
	}
	return typ
}

func mustTupleABIType(components []abi.ArgumentMarshaling) abi.Type {
	typ, err := abi.NewType("tuple", "structStream", components)
	if err != nil {
		panic(err)
	}
	return typ
}

func mustTupleSliceABIType(components []abi.ArgumentMarshaling) abi.Type {
	typ, err := abi.NewType("tuple[]", "structSetMiniblock[]", components)
	if err != nil {
		panic(err)
	}
	return typ
}

func mustParseABI(raw string) abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(raw))
	if err != nil {
		panic(err)
	}
	return parsed
}

// EncodeRevertString encodes Solidity's standard Error(string) revert payload (0x08c379a0...).
func EncodeRevertString(reason string) []byte {
	packed, err := stringArg.Pack(reason)
	if err != nil {
		panic(err)
	}
	out := make([]byte, 0, 4+len(packed))
	out = append(out, errorStringSelector...)
	out = append(out, packed...)
	return out
}

// ContractABIs holds all parsed RiverRegistry facet ABIs and selector dispatch tables.
type ContractABIs struct {
	StreamABI   abi.ABI
	NodeABI     abi.ABI
	OperatorABI abi.ABI
	ConfigABI   abi.ABI
	OwnableABI  abi.ABI

	// selector (4 bytes) -> method descriptor
	Methods map[[4]byte]*MethodBinding

	// Event topic0 hashes
	TopicStreamUpdated                   common.Hash
	TopicStreamLastMiniblockUpdateFailed common.Hash
	TopicNodeAdded                       common.Hash
	TopicNodeRemoved                     common.Hash
	TopicNodeStatusUpdated               common.Hash
	TopicNodeUrlUpdated                  common.Hash
	TopicNodeCometBftPubKeyUpdated       common.Hash
	TopicOperatorAdded                   common.Hash
	TopicOperatorRemoved                 common.Hash
	TopicConfigurationChanged            common.Hash
	TopicConfigurationManagerAdded       common.Hash
	TopicConfigurationManagerRemoved     common.Hash
}

type MethodBinding struct {
	Facet    string
	Method   abi.Method
	ReadOnly bool
}

func LoadContractABIs() (*ContractABIs, error) {
	streamABI := *river.StreamRegistry.ABI()

	nodeABI, err := river.NodeRegistryV1MetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("parse NodeRegistry ABI: %w", err)
	}
	opABI, err := river.OperatorRegistryV1MetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("parse OperatorRegistry ABI: %w", err)
	}
	cfgABI, err := river.RiverConfigV1MetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("parse RiverConfig ABI: %w", err)
	}

	c := &ContractABIs{
		StreamABI:   streamABI,
		NodeABI:     *nodeABI,
		OperatorABI: *opABI,
		ConfigABI:   *cfgABI,
		OwnableABI:  ownableABI,
		Methods:     make(map[[4]byte]*MethodBinding),

		TopicStreamUpdated:                   streamABI.Events["StreamUpdated"].ID,
		TopicStreamLastMiniblockUpdateFailed: streamABI.Events["StreamLastMiniblockUpdateFailed"].ID,
		TopicNodeAdded:                       nodeABI.Events["NodeAdded"].ID,
		TopicNodeRemoved:                     nodeABI.Events["NodeRemoved"].ID,
		TopicNodeStatusUpdated:               nodeABI.Events["NodeStatusUpdated"].ID,
		TopicNodeUrlUpdated:                  nodeABI.Events["NodeUrlUpdated"].ID,
		TopicNodeCometBftPubKeyUpdated:       nodeABI.Events["NodeCometBftPubKeyUpdated"].ID,
		TopicOperatorAdded:                   opABI.Events["OperatorAdded"].ID,
		TopicOperatorRemoved:                 opABI.Events["OperatorRemoved"].ID,
		TopicConfigurationChanged:            cfgABI.Events["ConfigurationChanged"].ID,
		TopicConfigurationManagerAdded:       cfgABI.Events["ConfigurationManagerAdded"].ID,
		TopicConfigurationManagerRemoved:     cfgABI.Events["ConfigurationManagerRemoved"].ID,
	}

	register := func(facet string, a abi.ABI) {
		for _, m := range a.Methods {
			var sel [4]byte
			copy(sel[:], m.ID)
			c.Methods[sel] = &MethodBinding{
				Facet:    facet,
				Method:   m,
				ReadOnly: m.IsConstant(),
			}
		}
	}
	register("stream", c.StreamABI)
	register("node", c.NodeABI)
	register("operator", c.OperatorABI)
	register("config", c.ConfigABI)
	register("ownable", c.OwnableABI)

	return c, nil
}

// PublicReadOnlySelectors returns the exact set of eth_call selectors allowed on the public endpoint.
func (c *ContractABIs) IsPublicReadAllowed(sel [4]byte) bool {
	b, ok := c.Methods[sel]
	if !ok || !b.ReadOnly {
		return false
	}
	switch b.Method.Name {
	case "getAllNodes",
		"getNode",
		"isNode",
		"getNodeCount",
		"getAllNodeAddresses",
		"getLastNodeIndex",
		"getStream",
		"getStreamWithGenesis",
		"isStream",
		"getStreamCount",
		"getStreamCountOnNode",
		"isOperator",
		"getAllOperators",
		"owner":
		return true
	default:
		return false
	}
}

// EventLog represents a single EVM log emitted during a registry state mutation.
type EventLog struct {
	Address common.Address
	Topic0  common.Hash
	Topic1  *common.Hash
	Topic2  *common.Hash
	Data    []byte
}

func hashPtr(h common.Hash) *common.Hash { return &h }

func addressTopic(addr common.Address) *common.Hash {
	h := common.BytesToHash(addr.Bytes())
	return &h
}

func uint8Topic(v uint8) *common.Hash {
	h := common.BigToHash(new(big.Int).SetUint64(uint64(v)))
	return &h
}

func (c *ContractABIs) MakeStreamUpdatedLog(
	contractAddr common.Address,
	eventType river.StreamUpdatedEventType,
	innerData []byte,
) (EventLog, error) {
	// StreamUpdated(StreamEventType indexed eventType, bytes data)
	nonIndexed := c.StreamABI.Events["StreamUpdated"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(innerData)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicStreamUpdated,
		Topic1:  uint8Topic(uint8(eventType)),
		Data:    data,
	}, nil
}

func (c *ContractABIs) PackStreamIDAndStream(streamID [32]byte, stream river.Stream) ([]byte, error) {
	return streamIdAndStreamArgs.Pack(streamID, stream)
}

func (c *ContractABIs) PackSetMiniblockSlice(mbs []river.SetMiniblock) ([]byte, error) {
	return setMiniblockSliceArgs.Pack(mbs)
}

func (c *ContractABIs) MakeStreamLastMiniblockUpdateFailedLog(
	contractAddr common.Address,
	streamID [32]byte,
	lastMBHash [32]byte,
	lastMBNum uint64,
	reason string,
) (EventLog, error) {
	nonIndexed := c.StreamABI.Events["StreamLastMiniblockUpdateFailed"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(streamID, lastMBHash, lastMBNum, reason)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicStreamLastMiniblockUpdateFailed,
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeNodeAddedLog(
	contractAddr common.Address,
	nodeAddr common.Address,
	operator common.Address,
	url string,
	status uint8,
) (EventLog, error) {
	nonIndexed := c.NodeABI.Events["NodeAdded"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(url, status)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicNodeAdded,
		Topic1:  addressTopic(nodeAddr),
		Topic2:  addressTopic(operator),
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeNodeRemovedLog(contractAddr, nodeAddr common.Address) EventLog {
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicNodeRemoved,
		Topic1:  addressTopic(nodeAddr),
		Data:    []byte{},
	}
}

func (c *ContractABIs) MakeNodeStatusUpdatedLog(
	contractAddr common.Address,
	nodeAddr common.Address,
	status uint8,
) (EventLog, error) {
	nonIndexed := c.NodeABI.Events["NodeStatusUpdated"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(status)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicNodeStatusUpdated,
		Topic1:  addressTopic(nodeAddr),
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeNodeUrlUpdatedLog(
	contractAddr common.Address,
	nodeAddr common.Address,
	url string,
) (EventLog, error) {
	nonIndexed := c.NodeABI.Events["NodeUrlUpdated"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(url)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicNodeUrlUpdated,
		Topic1:  addressTopic(nodeAddr),
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeNodeCometBftPubKeyUpdatedLog(
	contractAddr common.Address,
	nodeAddr common.Address,
	pubKey [32]byte,
) (EventLog, error) {
	nonIndexed := c.NodeABI.Events["NodeCometBftPubKeyUpdated"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(pubKey)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicNodeCometBftPubKeyUpdated,
		Topic1:  addressTopic(nodeAddr),
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeOperatorLog(contractAddr common.Address, topic common.Hash, op common.Address) EventLog {
	return EventLog{
		Address: contractAddr,
		Topic0:  topic,
		Topic1:  addressTopic(op),
		Data:    []byte{},
	}
}

func (c *ContractABIs) MakeConfigurationChangedLog(
	contractAddr common.Address,
	key [32]byte,
	blockNum uint64,
	value []byte,
	deleted bool,
) (EventLog, error) {
	nonIndexed := c.ConfigABI.Events["ConfigurationChanged"].Inputs.NonIndexed()
	data, err := nonIndexed.Pack(key, blockNum, value, deleted)
	if err != nil {
		return EventLog{}, err
	}
	return EventLog{
		Address: contractAddr,
		Topic0:  c.TopicConfigurationChanged,
		Data:    data,
	}, nil
}

func (c *ContractABIs) MakeConfigManagerLog(contractAddr common.Address, topic common.Hash, manager common.Address) EventLog {
	return EventLog{
		Address: contractAddr,
		Topic0:  topic,
		Topic1:  addressTopic(manager),
		Data:    []byte{},
	}
}

// ComputeSyntheticBlockHash deterministically derives a 32-byte block hash from chainId and blockNum.
func ComputeSyntheticBlockHash(chainID uint64, blockNum uint64) common.Hash {
	var buf bytes.Buffer
	buf.WriteString("river-registry-rpc-block:")
	fmt.Fprintf(&buf, "%d:%d", chainID, blockNum)
	return crypto.Keccak256Hash(buf.Bytes())
}
