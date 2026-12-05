package main

import (
	"fmt"
	"log"
	"math/big"
	"strconv"

	"github.com/ava-labs/icm-services/abi-bindings/go/ictt/TokenHome/ERC20TokenHome"
	"github.com/ava-labs/icm-services/abi-bindings/go/ictt/TokenRemote/NativeTokenRemote"
	"github.com/ava-labs/icm-services/abi-bindings/go/ictt/mocks/ExampleERC20Decimals"
	"github.com/ava-labs/icm-services/abi-bindings/go/subnet-evm/INativeMinter"
	"github.com/ava-labs/icm-services/abi-bindings/go/teleporter/registry/TeleporterRegistry"
	"github.com/ava-labs/libevm/accounts/abi/bind"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/common/hexutil"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/crypto"
)

const (
	gasToNativeRemote = 135_000 // requiredGasLimit when the destination is a NativeTokenRemote
	gasToERC20Home    = 100_000 // requiredGasLimit when the destination is an ERC20TokenHome
)

var (
	zero      = common.Address{}
	big0      = big.NewInt(0)
	call      = &bind.CallOpts{}
	minterRol = map[int64]string{0: "none", 1: "enabled", 2: "admin", 3: "manager"}
)

// ---- bound contracts ----

// erc20 binds any ERC20 through the test-token binding: it only needs the standard ERC20 ABI.
func (a *app) erc20() *exampleerc20decimals.ExampleERC20Decimals {
	t := envAddr("TOKEN", a.st.Token)
	if t == zero {
		log.Fatal("no token: set TOKEN, or run deploy-test-token")
	}
	c, err := exampleerc20decimals.NewExampleERC20Decimals(t, a.home)
	must(err)
	return c
}

func (a *app) tokenAddr() common.Address { return envAddr("TOKEN", a.st.Token) }

func (a *app) homeTT() *erc20tokenhome.ERC20TokenHome {
	if a.st.HomeTT == zero {
		log.Fatal("no TokenHome yet: run deploy-home")
	}
	c, err := erc20tokenhome.NewERC20TokenHome(a.st.HomeTT, a.home)
	must(err)
	return c
}

func (a *app) remoteTT() *nativetokenremote.NativeTokenRemote {
	if a.st.RemoteTT == zero {
		log.Fatal("no TokenRemote yet: run deploy-remote")
	}
	c, err := nativetokenremote.NewNativeTokenRemote(a.st.RemoteTT, a.remote)
	must(err)
	return c
}

func registry(addr common.Address, c *chain) *teleporterregistry.TeleporterRegistry {
	r, err := teleporterregistry.NewTeleporterRegistry(addr, c)
	must(err)
	return r
}

func (a *app) remoteRegistry() common.Address {
	return envAddr("REMOTE_REGISTRY", common.HexToAddress(fromChains("l1", "registry", a.st.RemoteRegistry.Hex())))
}

func (a *app) minter() *inativeminter.INativeMinter {
	m, err := inativeminter.NewINativeMinter(nativeMinter, a.remote)
	must(err)
	return m
}

func (a *app) settings() erc20tokenhome.RemoteTokenTransferrerSettings {
	s, err := a.homeTT().GetRemoteTokenTransferrerSettings(call, a.remote.bcID, a.st.RemoteTT)
	must(err)
	return s
}

func (a *app) decimals() uint8 {
	d, err := a.erc20().Decimals(call)
	must(err)
	return d
}

// ---- Step 1 ----

func (a *app) check() {
	failed := 0
	soft := func(ok bool, format string, args ...any) {
		mark := " ok "
		if !ok {
			mark, failed = "FAIL", failed+1
		}
		fmt.Printf("  %s %s\n", mark, fmt.Sprintf(format, args...))
	}
	for _, c := range []*chain{a.home, a.remote} {
		bal, err := c.BalanceAt(ctx(), a.me, nil)
		must(err)
		code, err := c.CodeAt(ctx(), teleporterAddr, nil)
		must(err)
		fmt.Printf("%s: chainID %s, blockchainID %s (%s)\n", c.name, c.chainID, hexutil.Encode(c.bcID[:]), c.bcID)
		soft(bal.Sign() > 0, "deployer %s has gas: %s wei", a.me, bal)
		soft(len(code) > 0, "TeleporterMessenger v1.0.0 deployed at %s (else: setup-l1-icm)", teleporterAddr)
	}

	for _, r := range []struct {
		c    *chain
		addr common.Address
	}{{a.home, a.homeRegistry}, {a.remote, a.remoteRegistry()}} {
		if r.addr == zero {
			soft(false, "%s: TeleporterRegistry set (REMOTE_REGISTRY, or run setup-l1-icm)", r.c.name)
			continue
		}
		latest, err := registry(r.addr, r.c).GetLatestTeleporter(call)
		soft(err == nil && latest == teleporterAddr, "%s: registry %s latest messenger %s == %s (err: %v)", r.c.name, r.addr, latest, teleporterAddr, err)
	}

	admin := crypto.PubkeyToAddress(a.minterKey.PublicKey)
	role, err := a.minter().ReadAllowList(call, admin)
	soft(err == nil && role.Int64() >= 2, "L1: native minter precompile enabled and %s is admin/manager (role: %s, err: %v)",
		admin, minterRol[roleOr(role)], err)

	if t := a.tokenAddr(); t != zero {
		d, err := a.erc20().Decimals(call)
		soft(err == nil && d <= 18, "home: token %s decimals %d <= 18 (err: %v)", t, d, err)
	} else {
		soft(false, "home: TOKEN set (or run deploy-test-token)")
	}
	if failed > 0 {
		log.Fatalf("%d check(s) failed", failed)
	}
	fmt.Println("all checks passed; also confirm the l1 relayer's /health (port 8085) returns 200 before register")
}

func roleOr(r *big.Int) int64 {
	if r == nil {
		return -1
	}
	return r.Int64()
}

// setupL1ICM installs Teleporter v1.0.0 and a registry on the L1 when they are missing.
func (a *app) setupL1ICM() {
	code, err := a.remote.CodeAt(ctx(), teleporterAddr, nil)
	must(err)
	if len(code) > 0 {
		fmt.Println("TeleporterMessenger already on the L1")
	} else {
		const base = "https://github.com/ava-labs/teleporter/releases/download/v1.0.0/"
		deployer := common.HexToAddress(fetch(base + "TeleporterMessenger_Deployer_Address_v1.0.0.txt"))
		want := common.HexToAddress(fetch(base + "TeleporterMessenger_Contract_Address_v1.0.0.txt"))
		assert(want == teleporterAddr, "release contract address %s == %s", want, teleporterAddr)
		raw := common.FromHex(fetch(base + "TeleporterMessenger_Deployment_Transaction_v1.0.0.txt"))

		ten := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)) // the keyless deployer needs exactly 10 native
		bal, err := a.remote.BalanceAt(ctx(), deployer, nil)
		must(err)
		if bal.Cmp(ten) < 0 {
			sendValue(a.remote, a.key, deployer, new(big.Int).Sub(ten, bal), "fund Teleporter deployer")
		}
		tx := new(types.Transaction)
		must(tx.UnmarshalBinary(raw))
		if err := a.remote.SendTransaction(ctx(), tx); err != nil {
			log.Fatalf("Teleporter deploy tx rejected: %v\n"+
				"It is a keyless pre-EIP-155 tx. If the error mentions replay protection, add %s to\n"+
				"\"allow-unprotected-tx-hashes\" in the L1's chain config and restart the node, or put the\n"+
				"messenger in genesis. If it mentions gas price, the L1's min base fee is above the tx's.", err, tx.Hash())
		}
		wait(a.remote, tx, "deploy TeleporterMessenger v1.0.0")
		code, err = a.remote.CodeAt(ctx(), teleporterAddr, nil)
		must(err)
		assert(len(code) > 0, "TeleporterMessenger code at %s", teleporterAddr)
	}

	if reg := a.remoteRegistry(); reg != zero {
		fmt.Println("using TeleporterRegistry", reg)
	} else {
		entries := []teleporterregistry.ProtocolRegistryEntry{{Version: big.NewInt(1), ProtocolAddress: teleporterAddr}}
		transact(a.remote, a.key, nil, "deploy TeleporterRegistry", func(o *bind.TransactOpts) (*types.Transaction, error) {
			addr, tx, _, err := teleporterregistry.DeployTeleporterRegistry(o, a.remote, entries)
			a.st.RemoteRegistry = addr
			return tx, err
		})
		a.st.save()
	}
	latest, err := registry(a.remoteRegistry(), a.remote).GetLatestTeleporter(call)
	must(err)
	assert(latest == teleporterAddr, "L1 registry %s latest messenger == %s", a.remoteRegistry(), teleporterAddr)
}

func (a *app) deployTestToken() {
	if a.st.Token != zero {
		fmt.Println("test token already deployed:", a.st.Token)
		return
	}
	transact(a.home, a.key, nil, "deploy test ERC20", func(o *bind.TransactOpts) (*types.Transaction, error) {
		addr, tx, _, err := exampleerc20decimals.DeployExampleERC20Decimals(o, a.home, 18)
		a.st.Token = addr
		return tx, err
	})
	a.st.save()
	assert(a.decimals() == 18, "test token %s has 18 decimals (unset TOKEN to use it)", a.st.Token)
}

// ---- Step 2 ----

func (a *app) deployHome() {
	fmt.Println("Step 2: ERC20TokenHome on", a.home.name)
	if a.st.HomeTT != zero {
		fmt.Println("  already deployed:", a.st.HomeTT)
	} else {
		token, dec := a.tokenAddr(), a.decimals()
		version, err := registry(a.homeRegistry, a.home).LatestVersion(call)
		must(err)
		transact(a.home, a.key, nil, "deploy ERC20TokenHome", func(o *bind.TransactOpts) (*types.Transaction, error) {
			addr, tx, _, err := erc20tokenhome.DeployERC20TokenHome(o, a.home, a.homeRegistry, a.manager, version, token, dec)
			a.st.HomeTT = addr
			return tx, err
		})
		a.st.save()
	}
	h := a.homeTT()
	tok, err := h.GetTokenAddress(call)
	must(err)
	id, err := h.GetBlockchainID(call)
	must(err)
	owner, err := h.Owner(call)
	must(err)
	assert(tok == a.tokenAddr(), "getTokenAddress == %s", tok)
	assert(id == a.home.bcID, "getBlockchainID == home blockchain ID")
	assert(owner == a.manager, "owner == teleporterManager %s", owner)
	fmt.Println("  HOME_TT =", a.st.HomeTT)
}

// ---- Step 3 ----

func (a *app) deployRemote() {
	fmt.Println("Step 3: NativeTokenRemote on", a.remote.name)
	dec := a.decimals()
	if a.st.RemoteTT != zero {
		fmt.Println("  already deployed:", a.st.RemoteTT)
	} else {
		a.homeTT() // must exist
		reg := a.remoteRegistry()
		if reg == zero {
			log.Fatal("no L1 TeleporterRegistry: set REMOTE_REGISTRY or run setup-l1-icm")
		}
		version, err := registry(reg, a.remote).LatestVersion(call)
		must(err)
		imbalance := mustUnits("INITIAL_RESERVE_IMBALANCE", "", 18)
		pct, err := strconv.ParseInt(env("BURN_REWARD_PCT", "1"), 10, 64)
		if err != nil || pct < 0 || pct > 99 {
			log.Fatalf("BURN_REWARD_PCT must be 0-99")
		}
		s := nativetokenremote.TokenRemoteSettings{
			TeleporterRegistryAddress: reg,
			TeleporterManager:         a.manager,
			MinTeleporterVersion:      version,
			TokenHomeBlockchainID:     a.home.bcID,
			TokenHomeAddress:          a.st.HomeTT,
			TokenHomeDecimals:         dec,
		}
		transact(a.remote, a.key, nil, "deploy NativeTokenRemote", func(o *bind.TransactOpts) (*types.Transaction, error) {
			addr, tx, _, err := nativetokenremote.DeployNativeTokenRemote(o, a.remote, s, mustEnv("NATIVE_SYMBOL"), imbalance, big.NewInt(pct))
			a.st.RemoteTT = addr
			return tx, err
		})
		a.st.save()
	}

	// ponytail: grant mint rights after deploying instead of predicting the address. Nothing mints
	// before the first inbound transfer (Step 6), and it avoids a nonce shift when the admin key == deployer.
	role, err := a.minter().ReadAllowList(call, a.st.RemoteTT)
	must(err)
	if role.Sign() == 0 {
		transact(a.remote, a.minterKey, nil, "nativeMinter.setEnabled(remote)", func(o *bind.TransactOpts) (*types.Transaction, error) {
			return a.minter().SetEnabled(o, a.st.RemoteTT)
		})
		role, err = a.minter().ReadAllowList(call, a.st.RemoteTT)
		must(err)
	}

	r := a.remoteTT()
	homeAddr, err := r.GetTokenHomeAddress(call)
	must(err)
	homeID, err := r.GetTokenHomeBlockchainID(call)
	must(err)
	mult, err := r.GetTokenMultiplier(call)
	must(err)
	mulOnRemote, err := r.GetMultiplyOnRemote(call)
	must(err)
	collat, err := r.GetIsCollateralized(call)
	must(err)
	wantMult := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(18-dec)), nil)
	assert(homeAddr == a.st.HomeTT, "getTokenHomeAddress == %s", homeAddr)
	assert(homeID == a.home.bcID, "getTokenHomeBlockchainID == home blockchain ID")
	assert(mult.Cmp(wantMult) == 0 && mulOnRemote == (dec < 18), "multiplier %s, multiplyOnRemote %v (home %d decimals -> 18)", mult, mulOnRemote, dec)
	assert(role.Sign() > 0, "native minter role of remote: %s", minterRol[role.Int64()])
	if !collat {
		fmt.Println("  ok  getIsCollateralized == false (turns true after the first transfer in Step 6)")
	}
	fmt.Println("  REMOTE_TT =", a.st.RemoteTT)
}

// ---- Step 4 ----

func (a *app) register() {
	fmt.Println("Step 4: register remote with home")
	if !a.settings().Registered {
		transact(a.remote, a.key, nil, "registerWithHome", func(o *bind.TransactOpts) (*types.Transaction, error) {
			return a.remoteTT().RegisterWithHome(o, nativetokenremote.TeleporterFeeInfo{FeeTokenAddress: zero, Amount: big0})
		})
		poll("RemoteRegistered on home", func() bool { return a.settings().Registered })
	}
	s := a.settings()
	assert(s.Registered, "registered: collateralNeeded %s, tokenMultiplier %s, multiplyOnRemote %v", s.CollateralNeeded, s.TokenMultiplier, s.MultiplyOnRemote)
}

// ---- Step 5 ----

func (a *app) collateral() {
	fmt.Println("Step 5: add collateral")
	s := a.settings()
	assert(s.Registered, "remote registered (else run register)")
	if s.CollateralNeeded.Sign() > 0 {
		bal, err := a.erc20().BalanceOf(call, a.me)
		must(err)
		assert(bal.Cmp(s.CollateralNeeded) >= 0, "your token balance %s covers collateralNeeded %s", bal, s.CollateralNeeded)
		a.approve(s.CollateralNeeded)
		transact(a.home, a.key, nil, "addCollateral", func(o *bind.TransactOpts) (*types.Transaction, error) {
			return a.homeTT().AddCollateral(o, a.remote.bcID, a.st.RemoteTT, s.CollateralNeeded)
		})
	}
	assert(a.settings().CollateralNeeded.Sign() == 0, "collateralNeeded == 0")
}

func (a *app) approve(amount *big.Int) {
	transact(a.home, a.key, nil, "approve TokenHome", func(o *bind.TransactOpts) (*types.Transaction, error) {
		return a.erc20().Approve(o, a.st.HomeTT, amount)
	})
}

// ---- Step 6 ----

func (a *app) send() {
	fmt.Println("Step 6: home -> L1")
	s := a.settings()
	assert(s.Registered && s.CollateralNeeded.Sign() == 0, "remote registered and collateralized on home")
	amount := mustUnits("AMOUNT", "10", a.decimals())
	out := scale(amount, s.TokenMultiplier, s.MultiplyOnRemote)
	assert(out.Sign() > 0, "AMOUNT %s scales to %s native wei", amount, out)

	before, err := a.remote.BalanceAt(ctx(), a.me, nil)
	must(err)
	a.approve(amount)
	transact(a.home, a.key, nil, "TokenHome.send", func(o *bind.TransactOpts) (*types.Transaction, error) {
		return a.homeTT().Send(o, erc20tokenhome.SendTokensInput{
			DestinationBlockchainID:            a.remote.bcID,
			DestinationTokenTransferrerAddress: a.st.RemoteTT,
			Recipient:                          a.me,
			PrimaryFeeTokenAddress:             a.tokenAddr(),
			PrimaryFee:                         big0,
			SecondaryFee:                       big0,
			RequiredGasLimit:                   big.NewInt(gasToNativeRemote),
			MultiHopFallback:                   zero,
		}, amount)
	})
	want := new(big.Int).Add(before, out)
	poll("native coin on L1", func() bool {
		b, err := a.remote.BalanceAt(ctx(), a.me, nil)
		return err == nil && b.Cmp(want) >= 0
	})
	collat, err := a.remoteTT().GetIsCollateralized(call)
	must(err)
	assert(collat, "remote getIsCollateralized == true")
	a.printTransferred()
}

func (a *app) sendBack() {
	fmt.Println("Step 6: L1 -> home")
	s := a.settings()
	amount := mustUnits("AMOUNT", "10", 18)
	back := scale(amount, s.TokenMultiplier, !s.MultiplyOnRemote)
	if s.MultiplyOnRemote {
		assert(new(big.Int).Mod(amount, s.TokenMultiplier).Sign() == 0, "AMOUNT is a whole multiple of the multiplier %s", s.TokenMultiplier)
	}
	before, err := a.erc20().BalanceOf(call, a.me)
	must(err)
	transact(a.remote, a.key, amount, "NativeTokenRemote.send", func(o *bind.TransactOpts) (*types.Transaction, error) {
		return a.remoteTT().Send(o, nativetokenremote.SendTokensInput{
			DestinationBlockchainID:            a.home.bcID,
			DestinationTokenTransferrerAddress: a.st.HomeTT,
			Recipient:                          a.me,
			PrimaryFeeTokenAddress:             a.st.RemoteTT,
			PrimaryFee:                         big0,
			SecondaryFee:                       big0,
			RequiredGasLimit:                   big.NewInt(gasToERC20Home),
			MultiHopFallback:                   zero,
		})
	})
	want := new(big.Int).Add(before, back)
	poll("ERC20 back on home", func() bool {
		b, err := a.erc20().BalanceOf(call, a.me)
		return err == nil && b.Cmp(want) >= 0
	})
	fmt.Printf("  ok  received %s token units on home\n", back)
	a.printTransferred()
}

func (a *app) printTransferred() {
	t, err := a.homeTT().GetTransferredBalance(call, a.remote.bcID, a.st.RemoteTT)
	must(err)
	fmt.Println("  home transferredBalance to remote:", t)
}

// ---- Step 8 ----

func (a *app) reportFees() {
	transact(a.remote, a.key, nil, "reportBurnedTxFees", func(o *bind.TransactOpts) (*types.Transaction, error) {
		return a.remoteTT().ReportBurnedTxFees(o, big.NewInt(gasToERC20Home))
	})
}

func (a *app) all() {
	a.deployHome()
	a.deployRemote()
	a.register()
	a.collateral()
	a.send()
	a.sendBack()
}
