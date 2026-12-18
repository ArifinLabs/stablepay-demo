// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";

/// @title MockStablecoin
/// @notice A 6-decimal ERC-20 for TESTNETS AND LOCAL DEVNETS ONLY.
/// @dev Anyone can mint: it is a faucet token for demos and tests, worth
///      nothing. It stands in for USDT on Sepolia and for both USDT and USDC
///      on a local Anvil node. Real USDT/USDC are never deployed by this repo.
contract MockStablecoin is ERC20 {
    constructor(string memory name_, string memory symbol_) ERC20(name_, symbol_) {}

    /// @notice USDT and USDC both use 6 decimals.
    function decimals() public pure override returns (uint8) {
        return 6;
    }

    /// @notice Faucet: mint test tokens to any address.
    function mint(address to, uint256 amount) external {
        _mint(to, amount);
    }
}
