// Renders app/Resources/AppIcon.icns: a moon and stars on a night gradient.
import AppKit

func render(_ px: Int) -> Data {
    let s = CGFloat(px)
    let img = NSImage(size: NSSize(width: s, height: s))
    img.lockFocus()
    let inset = s * 0.09
    let rect = NSRect(x: inset, y: inset, width: s - 2 * inset, height: s - 2 * inset)
    let path = NSBezierPath(roundedRect: rect, xRadius: rect.width * 0.225, yRadius: rect.width * 0.225)
    NSGradient(colors: [NSColor(calibratedRed: 0.10, green: 0.13, blue: 0.30, alpha: 1),
                        NSColor(calibratedRed: 0.03, green: 0.04, blue: 0.12, alpha: 1)])!.draw(in: path, angle: -90)
    NSColor(calibratedWhite: 1, alpha: 0.10).setStroke()
    path.lineWidth = max(1, s * 0.004)
    path.stroke()
    let cfg = NSImage.SymbolConfiguration(pointSize: s * 0.46, weight: .light)
        .applying(NSImage.SymbolConfiguration(paletteColors: [NSColor(calibratedRed: 0.86, green: 0.90, blue: 1.0, alpha: 1)]))
    if let sym = NSImage(systemSymbolName: "moon.stars.fill", accessibilityDescription: nil)?.withSymbolConfiguration(cfg) {
        let sz = sym.size
        sym.draw(in: NSRect(x: (s - sz.width) / 2, y: (s - sz.height) / 2, width: sz.width, height: sz.height))
    }
    img.unlockFocus()
    let rep = NSBitmapImageRep(data: img.tiffRepresentation!)!
    return rep.representation(using: .png, properties: [:])!
}

let set = CommandLine.arguments[1]
try? FileManager.default.createDirectory(atPath: set, withIntermediateDirectories: true)
for (name, px) in [("16x16", 16), ("16x16@2x", 32), ("32x32", 32), ("32x32@2x", 64), ("128x128", 128),
                   ("128x128@2x", 256), ("256x256", 256), ("256x256@2x", 512), ("512x512", 512), ("512x512@2x", 1024)] {
    try! render(px).write(to: URL(fileURLWithPath: "\(set)/icon_\(name).png"))
}
