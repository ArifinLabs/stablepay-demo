// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

import {Test} from "forge-std/Test.sol";
import {MockStablecoin} from "../src/MockStablecoin.sol";

contract MockStablecoinTest is Test {
    MockStablecoin token;
    address alice = makeAddr("alice");
    address bob = makeAddr("bob");

    event Transfer(address indexed from, address indexed to, uint256 value);

    function setUp() public {
        token = new MockStablecoin("Mock Tether USD", "USDT");
    }

    function test_SixDecimals() public view {
        assertEq(token.decimals(), 6);
        assertEq(token.symbol(), "USDT");
    }

    /// The watcher relies on the standard 3-topic Transfer event.
    function test_TransferEmitsStandardEvent() public {
        token.mint(alice, 2_500_000);
        vm.expectEmit(true, true, false, true, address(token));
        emit Transfer(alice, bob, 2_500_000);
        vm.prank(alice);
        assertTrue(token.transfer(bob, 2_500_000));
        assertEq(token.balanceOf(bob), 2_500_000);
    }

    function testFuzz_MintAddsToSupply(address to, uint128 amount) public {
        vm.assume(to != address(0));
        token.mint(to, amount);
        assertEq(token.balanceOf(to), amount);
        assertEq(token.totalSupply(), amount);
    }
}
