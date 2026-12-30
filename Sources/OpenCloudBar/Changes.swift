import AppKit
import Foundation
import SwiftUI

/// Recent Changes: what each successful sync did, read from rclone bisync's INFO output as it
/// arrives (ChangeCollector, off the main thread; nothing is kept beyond what is recorded), and
/// stored in activity.json in the sync state folder (the last 500). Same rules as the Go app
/// (cross/changes.go), which has the tests and the bisync lines this reads:
/// "- Path1 Queue copy to Path2 - <dest>", "- Path2 Queue delete - <path>" and the like, after
/// "Synching Path1 "<local>" with Path2 "<remote>"". Path1 is this Mac, Path2 OpenCloud. A
/// queued change counts only once rclone reports it done ("<path>: Copied (…)", "<path>: Deleted").
/// Renames aren't guessed (that could hide a real deletion). A merge (first sync, Repair,
/// automatic merge), and a sync that changed more than 200 files, is one summary line.
struct Change: Codable, Hashable, Identifiable {
    var time: Date
    var folder: String      // KeptFolder.key
    var name: String        // the folder's display name
    var path: String        // relative to the kept folder ("" for a summary)
    /// uploaded, downloaded, deleted here, deleted in OpenCloud, or summary.
    var action: String
    var text: String?
    /// What started the sync: "timer", "local change" or "server change" (live sync); nil for merges.
    var trigger: String?
    var id: String { "\(time.timeIntervalSince1970)|\(folder)|\(path)|\(action)|\(text ?? "")" }

    var isDeletion: Bool { action == "deleted here" || action == "deleted in OpenCloud" }
    var label: String {
        action == "summary" ? (text ?? "")
            : "\(name): \(path) \(Changes.words(action))"
                + (trigger == "local change" ? " (after a local change)" : trigger == "server change" ? " (after a change in OpenCloud)" : "")
    }
}

enum Changes {
    static let max = 500
    static let bulk = 200

    /// What started the sync, for the Activity list (" · Interval" and so on).
    static func triggerText(_ t: String?) -> String {
        switch t {
        case "local change": return " · Change on this Mac"
        case "server change": return " · Change in OpenCloud"
        case "timer": return " · Interval"
        default: return ""
        }
    }

    static func words(_ action: String) -> String {
        switch action {
        case "deleted here": return "deleted on this Mac (also removed from OpenCloud)"
        case "deleted in OpenCloud": return "deleted in OpenCloud (also removed here)"
        default: return action
        }
    }

    // Compiled once.
    private static func re(_ p: String) -> NSRegularExpression { try! NSRegularExpression(pattern: p) }
    nonisolated(unsafe) static let reSynching = re(#"Synching Path1 "(.*)" with Path2 "(.*)"\s*$"#)
    nonisolated(unsafe) static let reCopy = re(#"- Path[12]\s+Queue copy to (Path[12])\s+- (.*?)\s*$"#)
    nonisolated(unsafe) static let reDelete = re(#"- (Path[12])\s+Queue delete\s+- (.*?)\s*$"#)
    nonisolated(unsafe) static let reCopied = re(#"INFO\s+: (.+): Copied \("#)
    nonisolated(unsafe) static let reDeleted = re(#"INFO\s+: (.+): Deleted(?: \(.*\))?\s*$"#)
    /// bisync's copy phase: "INFO  : - Path1    Do queued copies to    - Path2".
    nonisolated(unsafe) static let rePhase = re(#"INFO\s+: - Path[12]\s+Do queued copies to\s+- (Path[12])\s*$"#)
    nonisolated(unsafe) static let reChecks = re(#"Checks:\s+([0-9]+) / ([0-9]+)"#)
    nonisolated(unsafe) static let reConflict = re(#"\.conflict[0-9]+(\.[^/]*)?$"#)

    static func groups(_ r: NSRegularExpression, _ s: String) -> [String]? {
        guard let m = r.firstMatch(in: s, range: NSRange(s.startIndex..., in: s)) else { return nil }
        return (0..<m.numberOfRanges).map { i in Range(m.range(at: i), in: s).map { String(s[$0]) } ?? "" }
    }

    /// The merge of a folder that was empty on both sides until now.
    static let kindEmptyBefore = "merge (it was empty)"

    static func skip(_ p: String) -> Bool {
        p.isEmpty || p == Backups.folderName || p.hasPrefix(Backups.folderName + "/") || groups(reConflict, p) != nil
    }

    /// A whole run's output at once (for checking against the Go app's tests).
    static func parse(_ output: String, kind: String, folder f: KeptFolder, now: Date = Date()) -> [Change] {
        let c = ChangeCollector()
        for l in output.split(separator: "\n") { c.line(String(l)) }
        return c.result(kind: kind, folder: f, now: now)
    }

    static func load(_ file: URL) -> [Change] {
        guard let d = try? Data(contentsOf: file) else { return [] }
        let dec = JSONDecoder()
        dec.dateDecodingStrategy = .iso8601
        guard let list = try? dec.decode([Change].self, from: d) else {
            // Damaged: keep it aside and start a new list.
            let bad = file.appendingPathExtension("bad")
            try? FileManager.default.removeItem(at: bad)
            try? FileManager.default.moveItem(at: file, to: bad)
            return []
        }
        return Array(list.suffix(max))
    }

    static func save(_ list: [Change], to file: URL) {
        let enc = JSONEncoder()
        enc.dateEncodingStrategy = .iso8601
        guard let d = try? enc.encode(Array(list.suffix(max))) else { return }
        try? FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
        try? d.write(to: file, options: .atomic)   // a temporary file, then a rename
    }
}

#if DEBUG
extension Changes {
    /// DEBUG builds only (`--self-check` runs it and quits).
    static func selfCheck() {
        let f = KeptFolder(path: "Docs", stateName: "Docs")
        // A name ending in a space: the queue line loses the space, the done line keeps it;
        // the copy phase still gives the direction. "Deleted (empty)" counts as a deletion.
        let out = """
        2026/11/18 02:23:32 INFO  : Synching Path1 "/L/" with Path2 "r:/R/"
        2026/11/18 02:23:32 INFO  : - Path2    Queue copy to Path1    - r:/R/a.txt\u{20}
        2026/11/18 02:23:32 INFO  : - Path2    Queue delete    - r:/R/gone.txt
        2026/11/18 02:23:33 INFO  : - Path2    Do queued copies to    - Path1
        2026/11/18 02:23:33 INFO  : a.txt : Copied (new)
        2026/11/18 02:23:33 INFO   : gone.txt: Deleted (empty)
        2026/11/18 02:23:34 INFO  : Path1: Updating listings
        2026/11/18 02:23:34 INFO  : stray.txt: Copied (new)
        """
        let c = parse(out, kind: "sync", folder: f, now: Date(timeIntervalSince1970: 0))
        precondition(c.map(\.action) == ["downloaded", "deleted here"] && c.first?.path == "a.txt ",
                     "Changes self-check: \(c.map { "\($0.action) \($0.path)" })")
        precondition(parse("2026/11/18 02:23:34 INFO  : x: Checked", kind: kindEmptyBefore, folder: f).isEmpty
                     && parse("2026/11/18 02:23:34 INFO  : x.txt: Copied (new)", kind: kindEmptyBefore, folder: f).first?.text?.hasPrefix("First sync of Docs") == true,
                     "Changes self-check: a folder that was empty")
        precondition(AppModel.filtersText(["- a"]) == "\(Backups.filter)\n- a\n", "Changes self-check: filters")
        precondition(AppModel.filtersText(["- a", " ! ", "+ b"]) == "\(Backups.filter)\n- a\n ! \n\(Backups.filter)\n+ b\n",
                     "Changes self-check: filters after !")
    }
}
#endif

/// Reads bisync's output line by line and keeps only what Recent Changes records: at most
/// `Changes.bulk` + 1 events, and counts.
final class ChangeCollector: @unchecked Sendable {
    private let lock = NSLock()
    private var root1 = "", root2 = ""
    private var events: [(action: String, path: String)] = []
    /// What bisync queued and hasn't done yet (relative path → action). A change is only
    /// recorded once rclone says it was done ("Copied (…)" / "Deleted"), so an aborted run's
    /// queued deletions are never reported as made.
    private var queued: [String: String] = [:]
    /// The side bisync is copying to now ("Path1"/"Path2"; "" outside a copy phase), as in
    /// cross/changes.go: a done line whose name doesn't match its queue line (a name ending in
    /// spaces, which the queue line loses) still gets its direction from the phase.
    private var destination = ""
    private var counts: [String: Int] = [:]
    private var copied = 0, compared = -1
    /// Paths written on this Mac (downloads, deletions from OpenCloud), for live sync.
    private var wrote: [String] = []
    private var wroteOver = false

    /// What the run wrote on this Mac, as far as its output says; true: more than that.
    func localWrites() -> ([String], Bool) {
        lock.lock(); defer { lock.unlock() }
        return (wrote, wroteOver)
    }

    func line(_ raw: String) {
        var l = raw.trimmingCharacters(in: CharacterSet(charactersIn: "\r\n"))
        if l.contains("\u{1b}") { l = l.replacingOccurrences(of: "\u{1b}\\[[0-9;]*m", with: "", options: .regularExpression) }
        lock.lock(); defer { lock.unlock() }
        if let m = Changes.groups(Changes.reSynching, l) { root1 = m[1]; root2 = m[2]; return }
        if let m = Changes.groups(Changes.rePhase, l) { destination = m[1]; return }
        if l.hasSuffix(": Updating listings") { destination = ""; return }
        if let m = Changes.groups(Changes.reChecks, l) { compared = Int(m[2]) ?? compared; return }
        /// rclone did a queued change: now it counts.
        func done(_ rel: String, copy: Bool) {
            let trimmed = rel.replacingOccurrences(of: #"\s+$"#, with: "", options: .regularExpression)
            let key = queued[rel] != nil ? rel : trimmed
            let action: String
            if let a = queued[key], (a == "uploaded" || a == "downloaded") == copy {
                queued[key] = nil
                action = a
            } else if !destination.isEmpty {
                action = destination == "Path1" ? (copy ? "downloaded" : "deleted in OpenCloud")
                                                : (copy ? "uploaded" : "deleted here")
                if destination == "Path1" {
                    if wrote.count < LiveSync.wroteCap { wrote.append(rel) } else { wroteOver = true }
                }
            } else { return }
            counts[action, default: 0] += 1
            if events.count <= Changes.bulk { events.append((action, rel)) }
        }
        if let m = Changes.groups(Changes.reCopied, l) {
            if !Changes.skip(m[1]) { copied += 1; done(m[1], copy: true) }
            return
        }
        if let m = Changes.groups(Changes.reDeleted, l) {
            if !Changes.skip(m[1]) { done(m[1], copy: false) }
            return
        }
        func add(_ side: String, _ p: String, _ action: String) {
            let root = side == "Path2" ? root2 : root1
            guard !root.isEmpty, p.hasPrefix(root) else { return }
            let rel = String(p.dropFirst(root.count))
            guard !Changes.skip(rel) else { return }
            queued[rel] = action
            // Live sync: what the run may write here (queued is enough; more is only safer).
            if action == "downloaded" || action == "deleted in OpenCloud" {
                if wrote.count < LiveSync.wroteCap { wrote.append(rel) } else { wroteOver = true }
            }
        }
        if let m = Changes.groups(Changes.reCopy, l) {
            add(m[1], m[2], m[1] == "Path1" ? "downloaded" : "uploaded")
        } else if let m = Changes.groups(Changes.reDelete, l) {
            add(m[1], m[2], m[1] == "Path1" ? "deleted in OpenCloud" : "deleted here")
        }
    }

    func result(kind: String, folder f: KeptFolder, now: Date) -> [Change] {
        lock.lock(); defer { lock.unlock() }
        if kind != "sync" {
            if kind == Changes.kindEmptyBefore, copied == 0 { return [] }   // still empty: nothing to tell, every interval
            let what = kind.contains("repair") ? "Repair" : kind.contains("first sync") || kind == Changes.kindEmptyBefore ? "First sync"
                : kind.contains("excludes") ? "Sync after the excludes changed" : "Merge"
            let text = compared >= 0 ? "\(what) of \(f.displayName): \(compared) files compared, \(copied) updated"
                : "\(what) of \(f.displayName): \(copied) updated"
            return [Change(time: now, folder: f.key, name: f.displayName, path: "", action: "summary", text: text)]
        }
        if counts.values.reduce(0, +) > Changes.bulk {
            let parts = ["uploaded", "downloaded", "deleted here", "deleted in OpenCloud"].compactMap { a in
                counts[a].map { "\($0) \(Changes.words(a))" }
            }
            return [Change(time: now, folder: f.key, name: f.displayName, path: "", action: "summary",
                           text: "Sync of \(f.displayName): " + parts.joined(separator: ", "))]
        }
        return events.map { Change(time: now, folder: f.key, name: f.displayName, path: $0.path, action: $0.action) }
    }
}

/// Settings ▸ Activity: the recent changes, newest first, searchable.
struct ActivityPage: View {
    @ObservedObject var model: AppModel
    @Local private var query = ""

    private var rows: [Change] {
        let all = model.recentChanges.reversed()
        let q = query.trimmingCharacters(in: .whitespaces)
        return q.isEmpty ? Array(all) : all.filter { $0.label.localizedCaseInsensitiveContains(q) }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("What the last syncs changed, newest first (the last 500 changes). A merge, such as a first sync or a Repair, and a sync that changed more than 200 files are one line each.")
                .font(.caption).foregroundStyle(.secondary)
            TextField("Search", text: $query).textFieldStyle(.roundedBorder).accessibilityLabel("Search recent changes")
            List(rows) { c in
                HStack {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(c.label).lineLimit(2)
                        Text(c.time.formatted(date: .abbreviated, time: .shortened) + Changes.triggerText(c.trigger))
                            .font(.caption).foregroundStyle(.secondary)
                    }
                    .accessibilityElement(children: .combine)
                    Spacer()
                    if model.changeExists(c) {
                        Button("Show in Finder") { model.reveal(c) }.accessibilityLabel("Show \(c.path) in Finder")
                        Button("Open OpenCloud") { model.openChangeInBrowser(c) }.accessibilityLabel("Open \(c.path) in OpenCloud in the browser")
                    }
                }
            }
            .accessibilityLabel("Recent changes")
            .overlay {
                if rows.isEmpty {
                    Text(model.recentChanges.isEmpty ? "No changes yet. They show up here after the next sync." : "Nothing matches.")
                        .foregroundStyle(.secondary)
                }
            }
        }
        .padding(12)
    }
}
