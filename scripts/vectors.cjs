// Public deterministic test keys. Never use these accounts for funds.
const {TronWeb} = require("tronweb")
const {transaction,crypto,abi} = require("tronweb").utils
const key = n => n.toString(16).padStart(64,"0")
const address = n => TronWeb.address.fromPrivateKey(key(n))
const hex = TronWeb.address.toHex
const vectors = ["1","9007199254740993","9223372036854775807"].map(Amount=>{
 const plan = {ID:"vector",Source:address(1),Destination:address(2),Token:address(3),
 Genesis:"01".repeat(32),Block:"00112233445566778899aabbccddeeff".repeat(2),
 Timestamp:1700000000000,FeeLimit:100000000,Amount}
 const value = {owner_address:hex(plan.Source),contract_address:hex(plan.Token),
 function_selector:"transfer(address,uint256)",
 parameter:abi.encodeParams(["address","uint256"],[plan.Destination,Amount]).slice(2)}
 const pb=transaction.txJsonToPb({raw_data:{
 ref_block_bytes:plan.Block.slice(12,16),ref_block_hash:plan.Block.slice(16,32),
 data:Buffer.from(plan.ID).toString("hex"),timestamp:plan.Timestamp,expiration:plan.Timestamp+600000,
 fee_limit:plan.FeeLimit,contract:[{type:"TriggerSmartContract",parameter:{value}}]}})
 const txID=transaction.txPbToTxID(pb).replace(/^0x/,"").toLowerCase()
 const sig=crypto.signTransaction(key(1),{txID}).signature[0]
 const signature=sig.slice(0,-2)+(parseInt(sig.slice(-2),16)-27).toString(16).padStart(2,"0")
 pb.addSignature(Buffer.from(signature,"hex"))
 return {plan,txID,signature,wire:Buffer.from(pb.serializeBinary()).toString("hex")}
})
console.log(JSON.stringify(vectors,null,2))
