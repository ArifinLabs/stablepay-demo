// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

import {Script, console} from "forge-std/Script.sol";
import {MockStablecoin} from "../src/MockStablecoin.sol";

/// @notice Deploys the mock tokens.
///
/// Local Anvil (deploys USDT then USDC from Anvil's first dev account, so the
/// addresses are deterministic on a fresh node):
///   forge script script/DeployMocks.s.sol --rpc-url http://localhost:8545 --broadcast \
///     --private-key 0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80
///
/// Sepolia (USDC is Circle's testnet contract, so only USDT is deployed):
///   DEPLOY_USDC=false forge script script/DeployMocks.s.sol --rpc-url $SEPOLIA_RPC_URL \
///     --broadcast --private-key $DEPLOYER_PRIVATE_KEY
contract DeployMocks is Script {
    function run() external {
        bool deployUsdc = vm.envOr("DEPLOY_USDC", true);
        vm.startBroadcast();
        MockStablecoin usdt = new MockStablecoin("Mock Tether USD", "USDT");
        console.log("USDT", address(usdt));
        if (deployUsdc) {
            MockStablecoin usdc = new MockStablecoin("Mock USD Coin", "USDC");
            console.log("USDC", address(usdc));
        }
        vm.stopBroadcast();
    }
}
