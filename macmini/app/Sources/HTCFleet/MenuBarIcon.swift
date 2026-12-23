import AppKit
import FleetCore

/// The menu bar's picture: the HTCondor mark in the menu bar's own color, and
/// how this Mac stands as a badge at its lower right.
enum MenuBarIcon {
    /// A badge: an SF Symbol in white on a disc of its color.
    struct Badge: Equatable {
        let symbol: String
        let color: NSColor
    }

    static func badge(for state: String?) -> Badge {
        switch state {
        case Glance.lending: return Badge(symbol: "checkmark.circle.fill", color: .systemGreen)
        case Glance.paused: return Badge(symbol: "pause.circle.fill", color: .systemGray)
        case Glance.notWorking: return Badge(symbol: "exclamationmark.circle.fill", color: .systemRed)
        case Glance.waiting: return Badge(symbol: "clock.circle.fill", color: .systemOrange)
        default: return Badge(symbol: "xmark.circle.fill", color: .systemGray)
        }
    }

    /// The picture for a state. Its colors are those of the appearance it is
    /// drawn in, so it is drawn again when the menu bar's appearance changes.
    static func image(state: String?, description: String) -> NSImage {
        let size = NSSize(width: 28, height: 18)
        let badge = badge(for: state)
        let image = NSImage(size: size, flipped: false) { _ in
            let height = size.width / aspect
            let markRect = NSRect(x: 0, y: size.height - height - 1, width: size.width, height: height)
            let badgeRect = NSRect(x: size.width - 11, y: 0, width: 11, height: 11)
            NSGraphicsContext.saveGraphicsState()
            // The mark leaves a gap around the badge.
            let clip = NSBezierPath(rect: NSRect(origin: .zero, size: size))
            clip.append(NSBezierPath(ovalIn: badgeRect.insetBy(dx: -1.5, dy: -1.5)))
            clip.windingRule = .evenOdd
            clip.addClip()
            NSColor.labelColor.setFill()
            mark(in: markRect).fill()
            NSGraphicsContext.restoreGraphicsState()
            // White under the symbol, so that its mark is white in any appearance.
            NSColor.white.setFill()
            NSBezierPath(ovalIn: badgeRect.insetBy(dx: 2, dy: 2)).fill()
            let config = NSImage.SymbolConfiguration(pointSize: badgeRect.height, weight: .bold)
                .applying(NSImage.SymbolConfiguration(paletteColors: [.white, badge.color]))
            if let symbol = NSImage(systemSymbolName: badge.symbol, accessibilityDescription: nil)?
                .withSymbolConfiguration(config) {
                symbol.draw(in: badgeRect)
            }
            return true
        }
        image.accessibilityDescription = description
        return image
    }

    /// The width of the mark over its height.
    private static let aspect: CGFloat = 1868.15 / 680.73

    /// The HTCondor mark, from docs/_static/logo.svg in HTCondor's source, with
    /// its points as fractions of its box and y upward.
    private static let start = NSPoint(x: 0.94323, y: 0.96730)
    private static let curves: [(NSPoint, NSPoint, NSPoint)] = [
        (NSPoint(x: 0.82414, y: 0.87428), NSPoint(x: 0.64555, y: 0.75954), NSPoint(x: 0.50822, y: 0.44867)),
        (NSPoint(x: 0.36631, y: 0.78968), NSPoint(x: 0.13827, y: 0.93752), NSPoint(x: 0.08439, y: 0.96767)),
        (NSPoint(x: 0.03654, y: 0.99449), NSPoint(x: -0.04106, y: 1.02596), NSPoint(x: 0.02635, y: 0.95897)),
        (NSPoint(x: 0.19069, y: 0.81511), NSPoint(x: 0.45260, y: 0.20975), NSPoint(x: 0.49789, y: 0.01889)),
        (NSPoint(x: 0.50384, y: -0.00617), NSPoint(x: 0.50967, y: -0.00617), NSPoint(x: 0.51673, y: 0.01811)),
        (NSPoint(x: 0.57118, y: 0.20582), NSPoint(x: 0.71542, y: 0.55740), NSPoint(x: 0.98136, y: 0.96073)),
        (NSPoint(x: 1.00980, y: 1.00120), NSPoint(x: 1.01189, y: 1.02101), NSPoint(x: 0.94322, y: 0.96731)),
    ]

    private static func mark(in rect: NSRect) -> NSBezierPath {
        func at(_ p: NSPoint) -> NSPoint {
            NSPoint(x: rect.minX + p.x * rect.width, y: rect.minY + p.y * rect.height)
        }
        let path = NSBezierPath()
        path.move(to: at(start))
        for (c1, c2, end) in curves {
            path.curve(to: at(end), controlPoint1: at(c1), controlPoint2: at(c2))
        }
        path.close()
        return path
    }
}
