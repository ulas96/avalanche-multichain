package evm

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ava-labs/avalanchego/graft/subnet-evm/accounts/abi/bind"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/precompile/contracts/warp"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/vms/evm/predicate"
	"github.com/ava-labs/avalanchego/vms/proposervm"
	"github.com/ava-labs/libevm/accounts/abi"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/types"

	"github.com/ulas96/avalanche-l1/internal/contracts/poamanager"
	"github.com/ulas96/avalanche-l1/internal/contracts/validatormanager"
)

// ICMInitializable.Disallowed: the implementation can't be initialized directly, only through the proxy.
const initDisallowed = 1

// Link placeholder for the ValidatorMessages library in ValidatorManagerBin.
const validatorMessagesPlaceholder = "__$fd0c147b4031eef6079b0498cbafa865f0$__"

// ponytail: one-function ABI, the only ProxyAdmin call we make (same signature in OZ 4.9 and 5).
var proxyAdminABI = mustABI(`[{"type":"function","name":"upgradeAndCall","stateMutability":"payable",
  "inputs":[{"name":"proxy","type":"address"},{"name":"implementation","type":"address"},{"name":"data","type":"bytes"}],"outputs":[]}]`)

// DeployValidatorManager deploys the ValidatorManager implementation (and its
// ValidatorMessages library), points the genesis proxy at it and initializes it
// in the same call. l1.Key must own the ProxyAdmin.
func DeployValidatorManager(ctx context.Context, l1 *Chain, proxy, proxyAdmin common.Address, s validatormanager.ValidatorManagerSettings) (common.Address, error) {
	o, err := l1.Opts(ctx)
	if err != nil {
		return common.Address{}, err
	}
	// The generated DeployValidatorManager sends the library and the contract back to back
	// with the same accepted nonce and drops the library error, so link by hand instead.
	lib, tx, _, err := validatormanager.DeployValidatorMessages(o, l1)
	if err != nil {
		return common.Address{}, fmt.Errorf("deploy ValidatorMessages: %w", err)
	}
	if _, err := l1.Wait(ctx, tx); err != nil {
		return common.Address{}, err
	}
	vmABI, err := validatormanager.ValidatorManagerMetaData.GetAbi()
	if err != nil {
		return common.Address{}, err
	}
	bin := strings.ReplaceAll(validatormanager.ValidatorManagerBin, validatorMessagesPlaceholder, lib.Hex()[2:])
	if o, err = l1.Opts(ctx); err != nil {
		return common.Address{}, err
	}
	impl, tx, _, err := bind.DeployContract(o, *vmABI, common.FromHex(bin), l1, uint8(initDisallowed))
	if err != nil {
		return common.Address{}, fmt.Errorf("deploy ValidatorManager: %w", err)
	}
	if _, err := l1.Wait(ctx, tx); err != nil {
		return common.Address{}, err
	}

	initData, err := vmABI.Pack("initialize", s)
	if err != nil {
		return common.Address{}, err
	}
	data, err := proxyAdminABI.Pack("upgradeAndCall", proxy, impl, initData)
	if err != nil {
		return common.Address{}, err
	}
	if _, err := l1.Send(ctx, &proxyAdmin, nil, data, 1_000_000, nil); err != nil {
		return common.Address{}, fmt.Errorf("ProxyAdmin.upgradeAndCall: %w", err)
	}
	return impl, nil
}

// WaitForPChainHeight produces blocks on chain c (0-value self-transfers) until its
// proposervm epoch references P-Chain height >= h. Since Granite, a Warp message is
// verified against the signers' validator set at the *receiving* chain's epoch P-Chain
// height, so nothing the L1 signs verifies until the receiver's epoch is past the conversion.
// Busy chains (Fuji/Mainnet C-Chain) are already past it; an idle local chain is not.
func WaitForPChainHeight(ctx context.Context, c *Chain, nodeURI string, blockchainID ids.ID, h uint64) error {
	pvm := proposervm.NewJSONRPCClient(nodeURI, blockchainID.String())
	for {
		epoch, err := pvm.GetCurrentEpoch(ctx)
		if err != nil {
			return err
		}
		if epoch.PChainHeight >= h {
			return nil
		}
		if _, err := c.Send(ctx, &c.Addr, nil, nil, 21_000, nil); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s epoch still at P-Chain height %d, need %d: %w", blockchainID, epoch.PChainHeight, h, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

// InitializeValidatorSet hands the manager the conversion data plus the
// P-Chain's signed attestation of it, carried as a Warp predicate.
func InitializeValidatorSet(ctx context.Context, l1 *Chain, proxy common.Address, d validatormanager.ConversionData, signedWarp []byte) error {
	vmABI, err := validatormanager.ValidatorManagerMetaData.GetAbi()
	if err != nil {
		return err
	}
	data, err := vmABI.Pack("initializeValidatorSet", d, uint32(0))
	if err != nil {
		return err
	}
	al := types.AccessList{{Address: warp.ContractAddress, StorageKeys: predicate.New(signedWarp)}}
	// ponytail: fixed gas like Subnet-EVM's own warp tests; gas estimation with predicates is not worth it here.
	_, err = l1.Send(ctx, &proxy, nil, data, 3_000_000, al)
	return err
}

// DeployPoAManager deploys PoAManager(owner, manager) and makes it the manager's owner.
// From then on only owner can add, remove or reweight validators, through the PoAManager.
func DeployPoAManager(ctx context.Context, l1 *Chain, owner, manager common.Address) (common.Address, error) {
	o, err := l1.Opts(ctx)
	if err != nil {
		return common.Address{}, err
	}
	poa, tx, _, err := poamanager.DeployPoAManager(o, l1, owner, manager)
	if err != nil {
		return common.Address{}, err
	}
	if _, err := l1.Wait(ctx, tx); err != nil {
		return common.Address{}, err
	}
	vm, err := validatormanager.NewValidatorManager(manager, l1)
	if err != nil {
		return common.Address{}, err
	}
	if o, err = l1.Opts(ctx); err != nil {
		return common.Address{}, err
	}
	tx, err = vm.TransferOwnership(o, poa)
	if err != nil {
		return common.Address{}, err
	}
	_, err = l1.Wait(ctx, tx)
	return poa, err
}

// Aggregate asks an icm-services signature-aggregator to collect BLS signatures
// for an unsigned Warp message from signingSubnet's validators.
func Aggregate(ctx context.Context, url string, unsigned, justification []byte, signingSubnet ids.ID) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{
		"message":           hex.EncodeToString(unsigned),
		"justification":     hex.EncodeToString(justification),
		"signing-subnet-id": signingSubnet.String(),
		"quorum-percentage": 67,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(url, "/")+"/aggregate-signatures", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		SignedMessage string `json:"signed-message"`
	}
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signature-aggregator: %s: %s", resp.Status, raw)
	}
	if err := json.Unmarshal(raw.Bytes(), &out); err != nil {
		return nil, fmt.Errorf("signature-aggregator response %q: %w", raw, err)
	}
	return hex.DecodeString(strings.TrimPrefix(out.SignedMessage, "0x"))
}

func mustABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}
	return a
}
