// Checks that an update archive is signed for the public key an installed app trusts,
// so a release never ships a key that cannot verify the next update.
// Usage: swift tools/verify-update-signature.swift <SUPublicEDKey> <sparkle:edSignature> <file>
import CryptoKit
import Foundation

let args = CommandLine.arguments
guard args.count == 4,
      let keyData = Data(base64Encoded: args[1]), let signature = Data(base64Encoded: args[2]),
      let key = try? Curve25519.Signing.PublicKey(rawRepresentation: keyData)
else {
    FileHandle.standardError.write("usage: verify-update-signature <base64 public key> <base64 signature> <file>\n".data(using: .utf8)!)
    exit(2)
}
let data = try Data(contentsOf: URL(fileURLWithPath: args[3]), options: .alwaysMapped)
guard key.isValidSignature(signature, for: data) else {
    FileHandle.standardError.write("\(args[3]): the signature does not match SUPublicEDKey\n".data(using: .utf8)!)
    exit(1)
}
print("\(args[3]): signed for SUPublicEDKey")
