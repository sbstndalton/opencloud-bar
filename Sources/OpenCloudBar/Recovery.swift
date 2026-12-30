import Foundation

/// How a bisync run ended, read from rclone's output. Same rules as classifyBisync in the
/// Go app (cross/recovery.go), which has the tests.
struct BisyncResult: Equatable {
    enum Outcome: Equatable {
        /// quit, sleep or a timeout: --recover picks up on the next run
        case interrupted
        /// the listings say the two sides differ ("out of sync"): a merge fixes it
        case drift
        /// sync history unusable for another reason (listings lost)
        case needsResync
        /// the filters file changed since the last sync: rclone wants a resync
        case filtersChanged
        /// safety abort: too many deletes, or all files changed on one side
        case bigChange
        /// one side holds nothing any more: a missing disk or folder, never applied to the other
        case emptySide
        case signedOut
        /// a sync that was cut off still holds the lock: it expires by itself
        case locked
        /// anything else: retried on the next run
        case failed
    }
    var outcome: Outcome
    /// drift: the first file whose listings differ
    var path: String?
    /// big change or empty side: "Path1" (this Mac) or "Path2" (OpenCloud), if rclone said
    var side: String?
    /// interrupted because it ran too long (not quit or sleep)
    var timeout = false

    /// A line about one file, or progress: at INFO rclone writes one for every file.
    private static func isFileLine(_ line: Substring) -> Bool {
        var l = line.utf8[...]
        // "2026/12/30 18:39:28 INFO  : text"
        if l.count > 20, l.first.map({ (48...57).contains($0) }) == true { l = l.dropFirst(20) }
        guard l.starts(with: "INFO".utf8) || l.starts(with: "DEBUG".utf8) else { return false }
        guard let r = line.range(of: ": ") else { return false }
        return !line[r.upperBound...].hasPrefix("Signal received: ")
    }

    /// `out` without the INFO and DEBUG lines, which name files: a file called "why we are out of
    /// sync, run --resync.txt" must not decide what happens to the folder. Only rclone's word
    /// that it got a signal is at INFO.
    static func verdictText(_ out: String) -> String {
        out.split(separator: "\n", omittingEmptySubsequences: false).filter { !isFileLine($0) }.joined(separator: "\n")
    }

    static func classify(_ r: Shell.Result) -> BisyncResult {
        // Stopped by this app: cut off, even if it was killed before it could say so.
        if r.stopped { return .init(outcome: .interrupted, timeout: r.status == 124) }
        return classify(r.output, timedOut: r.status == 124)
    }

    /// Order matters: after drift, --recover falls back to old listings that disagree the same
    /// way and rclone then says "retryable without --resync", so drift is checked first.
    static func classify(_ output: String, timedOut: Bool) -> BisyncResult {
        let out = verdictText(output)
        if out.contains(Auth.signedOutText) { return .init(outcome: .signedOut) }
        // rclone's own words on SIGINT/SIGTERM; file names are elsewhere on the line.
        if timedOut || out.contains("Signal received: ") || out.contains("Attempting to gracefully shutdown")
            || out.contains("Bisync interrupted") || out.contains("context canceled") {
            return .init(outcome: .interrupted, timeout: timedOut)
        }
        if out.contains("are out of sync, run --resync") || out.contains("not equal in listing. Path1: ") {
            var r = BisyncResult(outcome: .drift)
            for line in out.split(separator: "\n") where line.contains("not equal in listing.") {
                // The path follows the first " - " after Path2's value (paths may contain " - ").
                if let p2 = line.range(of: "Path2: "),
                   let range = line.range(of: " - ", range: p2.upperBound..<line.endIndex) {
                    let p = line[range.upperBound...].trimmingCharacters(in: .whitespaces)
                    if !p.isEmpty { r.path = p; break }
                }
            }
            return r
        }
        // Everything is gone on one side (rclone refuses that even with --force).
        for side in ["Path1", "Path2"] where out.contains("Empty current \(side) listing. ") {
            return .init(outcome: .emptySide, side: side)
        }
        if out.contains("Safety abort: ") || out.contains("Failed to bisync: too many deletes")
            || out.contains("Failed to bisync: all files were changed") {
            var r = BisyncResult(outcome: .bigChange)
            if let range = out.range(of: "Safety abort") {
                let line = out[range.lowerBound...].prefix { $0 != "\n" }
                if line.contains("Path2") { r.side = "Path2" } else if line.contains("Path1") { r.side = "Path1" }
            }
            return r
        }
        // rclone also says "retryable" here (--resilient), but retrying would fail forever.
        if out.contains("filters file has changed") { return .init(outcome: .filtersChanged) }
        if out.contains("prior lock file found: ") { return .init(outcome: .locked) }
        // Also called "retryable", but without (or with empty) listings every run ends like this one.
        if out.contains("cannot find prior Path1 or Path2 listings") || out.contains("empty prior Path") { return .init(outcome: .needsResync) }
        if out.contains("retryable without --resync") { return .init(outcome: .failed) }
        if out.contains("Must run --resync") || out.contains("--resync to recover") { return .init(outcome: .needsResync) }
        return .init(outcome: .failed)
    }
}

/// One automatic merge per folder per 24 hours, remembered on disk so a restart doesn't reset it.
enum AutoMerge {
    static let window: TimeInterval = 24 * 3600

    static func allowed(_ marker: URL, now: Date = Date()) -> Bool {
        guard let text = try? String(contentsOf: marker, encoding: .utf8),
              let t = ISOTime.date(text.trimmingCharacters(in: .whitespacesAndNewlines))
        else { return true }
        // A time far in the future (clock changed) doesn't block forever.
        return now.timeIntervalSince(t) >= window || t.timeIntervalSince(now) > window
    }

    /// Throws when the record can't be written: then there is no automatic merge, or the
    /// once-a-day limit wouldn't hold.
    static func record(_ marker: URL, now: Date = Date()) throws {
        try ISOTime.string(now).write(to: marker, atomically: true, encoding: .utf8)
    }

    /// The needs-repair text when the sides stay out of sync; `note` says what to do.
    static func driftReason(_ path: String?, _ note: String) -> String {
        let what = path.map { "“\(($0 as NSString).lastPathComponent)” keeps changing on both sides" }
            ?? "files keep changing on both sides"
        return "\(what); \(note)"
    }
}

// MARK: - Merge backups and emptied folders

/// Merges (first sync, Repair, automatic merge) keep every copy they overwrite: the older copy
/// goes to a dated folder, on this Mac under the state folder and in OpenCloud under
/// `.opencloud-bar-backups` at the top of the drive. Same layout as the Windows/Linux app.
/// Backups on this Mac are removed after 30 days.
enum Backups {
    static let folderName = ".opencloud-bar-backups"
    static let filter = "- \(folderName)/**"
    static let keep: TimeInterval = 30 * 24 * 3600

    private static func formatter() -> DateFormatter {
        let f = DateFormatter()
        f.locale = Locale(identifier: "en_US_POSIX")
        f.timeZone = TimeZone(identifier: "UTC")
        f.dateFormat = "yyyyMMdd'T'HHmmss'Z'"
        return f
    }

    static func stamp(_ d: Date = Date()) -> String { formatter().string(from: d) }

    static func localDir(_ stateURL: URL, _ stateName: String, _ stamp: String) -> URL {
        stateURL.appendingPathComponent("backups/\(stateName)/\(stamp)")
    }

    /// On the folder's own remote, outside the folder (rclone requires both).
    static func remoteDir(_ remoteSpec: String, _ stateName: String, _ stamp: String) -> String {
        remoteSpec + "\(folderName)/\(stateName)/\(stamp)"
    }

    static func args(_ stateURL: URL, _ remoteSpec: String, _ stateName: String, _ stamp: String) -> [String] {
        ["--backup-dir1", localDir(stateURL, stateName, stamp).path,
         "--backup-dir2", remoteDir(remoteSpec, stateName, stamp)]
    }

    /// True when two filters files differ only in the app's own line (new in 1.0): the user's
    /// excludes are the same, so an upgrade merges once by itself instead of asking for Repair.
    static func onlyAppFilterChanged(_ old: String, _ new: String) -> Bool {
        func strip(_ s: String) -> String {
            s.components(separatedBy: "\n").filter { $0.trimmingCharacters(in: .whitespaces) != filter }.joined(separator: "\n")
        }
        return old != new && strip(old) == strip(new)
    }

    /// Removes this Mac's backups of a folder older than 30 days (by the date in their name).
    static func prune(_ stateURL: URL, _ stateName: String, now: Date = Date()) {
        let dir = stateURL.appendingPathComponent("backups/\(stateName)")
        let fm = FileManager.default
        let f = formatter()
        for name in (try? fm.contentsOfDirectory(atPath: dir.path)) ?? [] {
            // "<stamp>-2" is a merge's second pass.
            if let t = f.date(from: String(name.split(separator: "-").first ?? "")), now.timeIntervalSince(t) > keep {
                try? fm.removeItem(at: dir.appendingPathComponent(name))
            }
        }
    }
}

/// True when the folder doesn't exist or holds no files (empty folders and .DS_Store don't
/// count). Stops at the first real file.
func localMissingOrEmpty(_ dir: URL) -> Bool {
    let fm = FileManager.default
    var isDir: ObjCBool = false
    guard fm.fileExists(atPath: dir.path, isDirectory: &isDir), isDir.boolValue else { return true }
    guard let e = fm.enumerator(at: dir, includingPropertiesForKeys: [.isDirectoryKey], options: [],
                                errorHandler: { _, _ in true }) else { return true }
    for case let u as URL in e {
        if u.lastPathComponent == ".DS_Store" { continue }
        if (try? u.resourceValues(forKeys: [.isDirectoryKey]))?.isDirectory == false { return false }
    }
    return true
}

/// "just now", "5 min ago", "3 h ago", "2 days ago": the same words as the Windows/Linux app.
func agoText(_ d: Date, now: Date = Date()) -> String {
    let s = now.timeIntervalSince(d)
    if s < 60 { return "just now" }
    if s < 3600 { return "\(Int(s / 60)) min ago" }
    if s < 48 * 3600 { return "\(Int(s / 3600)) h ago" }
    return "\(Int(s / 86400)) days ago"
}

// MARK: - Updates

/// major.minor.patch with an optional pre-release ("1.2.3-rc.1"). Same rules as the Go app.
struct SemVer: Comparable {
    var n: [Int]
    var pre: String

    init?(_ s: String) {
        var t = s.trimmingCharacters(in: .whitespaces)
        if t.hasPrefix("v") { t.removeFirst() }
        if let plus = t.firstIndex(of: "+") { t = String(t[..<plus]) }
        var pre = ""
        if let dash = t.firstIndex(of: "-") { pre = String(t[t.index(after: dash)...]); t = String(t[..<dash]) }
        let parts = t.split(separator: ".", omittingEmptySubsequences: false)
        guard (2...3).contains(parts.count) else { return nil }
        var n: [Int] = []
        for p in parts {
            guard let v = Int(p), v >= 0, p.allSatisfy(\.isNumber) else { return nil }
            n.append(v)
        }
        while n.count < 3 { n.append(0) }
        self.n = n
        self.pre = pre
    }

    static func < (a: SemVer, b: SemVer) -> Bool {
        if a.n != b.n { return a.n.lexicographicallyPrecedes(b.n) }
        if a.pre == b.pre { return false }
        if a.pre.isEmpty { return false }
        if b.pre.isEmpty { return true }
        return a.pre < b.pre
    }

    /// Development builds (0.0.0, "-dev") are never offered updates.
    static func isDevBuild(_ v: String) -> Bool {
        guard let s = SemVer(v) else { return true }
        return s.pre.contains("dev") || s.n == [0, 0, 0]
    }

    static func updateAvailable(latest: String, running: String) -> Bool {
        guard !isDevBuild(running), let l = SemVer(latest), let r = SemVer(running) else { return false }
        return r < l
    }
}

struct UpdateState: Codable, Equatable {
    var latest: String?
    var url: String?
    var checkedAt: Date?
    var error: String?
    var checking = false

    var available: Bool { latest.map { SemVer.updateAvailable(latest: $0, running: Updates.running) } ?? false }
}

enum Updates {
    static let api = URL(string: "https://api.github.com/repos/sbstndalton/opencloud-bar/releases/latest")!
    static let pagePrefix = "https://github.com/sbstndalton/opencloud-bar/releases/"
    static let interval: TimeInterval = 24 * 3600
    private static let defaultsKey = "updateCheck"

    static var running: String {
        (Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String) ?? "0.0.0-dev"
    }
    static var isDevBuild: Bool { SemVer.isDevBuild(running) }

    static func load() -> UpdateState {
        guard let d = UserDefaults.standard.data(forKey: defaultsKey),
              var s = try? JSONDecoder().decode(UpdateState.self, from: d) else { return UpdateState() }
        s.checking = false
        return s
    }

    static func save(_ s: UpdateState) {
        if let d = try? JSONEncoder().encode(s) { UserDefaults.standard.set(d, forKey: defaultsKey) }
    }

    /// The wait after the nth failed check in a row: 15 min, doubling, at most 6 h. A failed
    /// check isn't the daily check, so without this it would be retried on every tick.
    static func retryDelay(_ failures: Int) -> TimeInterval {
        min(15 * 60 * pow(2, Double(max(0, failures - 1))), 6 * 3600)
    }

    static func due(_ s: UpdateState, now: Date = Date()) -> Bool {
        guard !s.checking, let t = s.checkedAt else { return !s.checking }
        return now.timeIntervalSince(t) >= interval || t > now
    }

    /// Asks GitHub for the newest (non-pre-release) release. No sign-in, nothing about the user.
    static func fetchLatest() async throws -> (tag: String, url: String) {
        var req = URLRequest(url: api)
        req.timeoutInterval = 20
        req.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
        req.setValue("OpenCloud-Bar/\(running)", forHTTPHeaderField: "User-Agent")
        let (data, resp) = try await URLSession.shared.data(for: req)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        if code == 404 { throw AuthError.message("No releases are published yet") }
        guard code == 200 else { throw AuthError.message("GitHub answered \(code)") }
        guard let obj = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let tag = obj["tag_name"] as? String, SemVer(tag) != nil else {
            throw AuthError.message("GitHub's answer has no release version")
        }
        var url = (obj["html_url"] as? String) ?? ""
        // Only ever open this project's own release pages.
        if !url.hasPrefix(pagePrefix) { url = pagePrefix + "latest" }
        return (tag, url)
    }
}

// MARK: - Sync activity

/// One file rclone is moving right now (a line of the progress block's "Transferring:" section).
/// `percent` is -1 when rclone doesn't know the size yet; `size`, `speed` and `eta` are rclone's
/// own text, empty when unknown. rclone doesn't say which way a file goes, so there is no direction.
struct Transfer: Equatable, Identifiable, Sendable {
    var folder: String   // the kept folder's key
    var name: String
    var percent: Int
    var size: String
    var speed: String
    var eta: String
    var id: String { folder + "\u{0}" + name }
}

/// bisync runs with `--stats 2s --stats-log-level NOTICE --stats-file-name-length 0`: every 2
/// seconds rclone prints a progress block. This reads the transferred-file count and the files
/// in flight from it and keeps the blocks out of the output (and so out of the sync log). It
/// mirrors statsFilter in cross/activity.go, which the Go tests check with real rclone v1.76
/// blocks. There is no Swift test target, so this port is only checked by `selfCheck()` below
/// (DEBUG builds, once at startup), which runs the same fixture. The lines are written by
/// rclone's accounting package, stats.go and Account.String:
///
///     Transferring:
///      * sub dir/big, file: v1 (45%).bin: 34% / 2.861 MiB, 1019.990 KiB/s, 1s
///      * b.bin:100% / 1.907 MiB, 976.550 KiB/s, -
///      * name: transferring               (size not known yet)
final class StatsFilter: @unchecked Sendable {
    // The name may hold ": ", ", " and "45%": the tail (percent, size, speed, ETA) is what is matched.
    private static let transferRe = try! NSRegularExpression(pattern: #"^\s*\*\s+(.*):\s*(\d{1,3})%\s*/\s*([^,]+),\s*([^,]+),\s*(\S.*?)\s*$"#)
    private static let bareRe = try! NSRegularExpression(pattern: #"^\s*\*\s+(.*):\s*transferring\s*$"#)

    /// One line of the "Transferring:" section (nil if it isn't one).
    static func parseTransfer(_ text: String, folder: String) -> Transfer? {
        let whole = NSRange(text.startIndex..., in: text)
        func group(_ m: NSTextCheckingResult, _ i: Int) -> String {
            Range(m.range(at: i), in: text).map { String(text[$0]).trimmingCharacters(in: .whitespaces) } ?? ""
        }
        if let m = transferRe.firstMatch(in: text, range: whole) {
            let name = Range(m.range(at: 1), in: text).map { String(text[$0]) } ?? ""
            guard !name.isEmpty else { return nil }
            let eta = group(m, 5)
            return Transfer(folder: folder, name: name, percent: min(Int(group(m, 2)) ?? 0, 100), size: group(m, 3),
                            speed: group(m, 4), eta: eta == "-" ? "" : eta)
        }
        if let m = bareRe.firstMatch(in: text, range: whole) {
            let name = Range(m.range(at: 1), in: text).map { String(text[$0]) } ?? ""
            return name.isEmpty ? nil : Transfer(folder: folder, name: name, percent: -1, size: "", speed: "", eta: "")
        }
        return nil
    }

    private let lock = NSLock()
    private var partial = Data()
    private var inStats = false
    private var inXfers = false   // inside the block's "Transferring:" section
    private var xfers: [Transfer] = []
    private var sig = ""          // this block's counts, for onProgress
    private let folder: String
    private let out: OutputBuffer
    private let log: LogStream?
    private let onLine: (@Sendable (String) -> Void)?
    private let onFiles: @Sendable (Int) -> Void
    private let onTransfers: (@Sendable ([Transfer]) -> Void)?
    private let onProgress: (@Sendable (String) -> Void)?

    /// Every line but the progress blocks goes to `out`, `log` and `onLine` (Recent Changes).
    /// `onTransfers` gets the files in flight once per progress block (empty when none).
    init(into out: OutputBuffer, log: LogStream? = nil, folder: String = "", onLine: (@Sendable (String) -> Void)? = nil,
         onTransfers: (@Sendable ([Transfer]) -> Void)? = nil, onProgress: (@Sendable (String) -> Void)? = nil,
         onFiles: @escaping @Sendable (Int) -> Void) {
        self.folder = folder
        self.onTransfers = onTransfers
        self.onProgress = onProgress
        self.out = out
        self.log = log
        self.onLine = onLine
        self.onFiles = onFiles
    }

    func feed(_ d: Data) {
        lock.lock(); defer { lock.unlock() }
        partial.append(d)
        var from = partial.startIndex
        while let i = partial[from...].firstIndex(of: UInt8(ascii: "\n")) {
            handle(Data(partial[from...i]))
            from = i + 1
        }
        if from > partial.startIndex { partial = Data(partial[from...]) }
    }

    func flush() {
        lock.lock(); defer { lock.unlock() }
        if !partial.isEmpty { handle(partial); partial = Data() }
    }

    private func handle(_ line: Data) {
        let text = String(decoding: line, as: UTF8.self).trimmingCharacters(in: CharacterSet(charactersIn: "\r\n"))
        if inStats {
            if text.trimmingCharacters(in: .whitespaces).isEmpty {
                inStats = false
                inXfers = false
                onTransfers?(xfers)
                // What moved: the counts, and each file in flight with its percentage (no speeds or ETAs).
                onProgress?(sig + xfers.map { "|\($0.name):\($0.percent)" }.joined())
                xfers = []
                sig = ""
            } else if text.trimmingCharacters(in: .whitespaces) == "Transferring:" {
                inXfers = true
            } else if inXfers {
                if let t = Self.parseTransfer(text, folder: folder) { xfers.append(t) }
            } else if let c = Self.counter(text) {
                sig += c + ";"
                if text.hasPrefix("Transferred:") { filesLine(text) }
            }
            return
        }
        // The first check spares nearly every line (one per file) the regex.
        if text.utf8.count < 40, text.contains(" NOTICE:"),
           text.range(of: #"^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d NOTICE:\s*$"#, options: .regularExpression) != nil {
            inStats = true
            sig = ""
            return
        }
        out.append(line)
        log?.write(line)
        onLine?(text)
    }

    /// Whether an output line shows the sync moving. bisync renews its lock on a timer, also
    /// while a transfer is stuck.
    static func isProgress(_ line: String) -> Bool {
        !line.trimmingCharacters(in: .whitespaces).isEmpty && !line.contains("INFO  : lock file renewed for ")
    }

    /// A progress block's count line without its rates: "Transferred: 1.2 GiB / 3 GiB" of
    /// "Transferred: 1.2 GiB / 3 GiB, 40%, 10 MiB/s, ETA 3m"; nil for other lines (Elapsed time…).
    /// "Checks: 0 / 0, -, Listed 1200" keeps its "Listed" count (a WebDAV listing's only sign of
    /// life) as "Checks: 0 / 0;Listed:1200", so the inactivity watchdog sees the listing moving.
    static func counter(_ text: String) -> String? {
        let t = text.trimmingCharacters(in: .whitespaces)
        guard ["Transferred:", "Checks:", "Listed", "Deleted:", "Renamed:", "Server Side"].contains(where: { t.hasPrefix($0) }) else { return nil }
        var s = String(t.prefix { $0 != "," })
        if let r = t.range(of: #"(?:^|, )Listed[ :]+(\d+)"#, options: .regularExpression),
           let n = t[r].range(of: #"\d+"#, options: .regularExpression) {
            s += ";Listed:\(t[r][n])"
        }
        return s
    }

    private func filesLine(_ text: String) {
        // "Transferred:   260 / 300, 87%" (files); the bytes line has units and doesn't parse.
        let rest = text.dropFirst("Transferred:".count).trimmingCharacters(in: .whitespaces)
        let parts = rest.split(separator: " ")
        if parts.count >= 3, parts[1] == "/", let n = Int(parts[0]) { onFiles(n) }
    }
}

/// The menu's first line while syncing: "Syncing “School” (2 of 3) · 12 files…".
func activityText(name: String?, index: Int, count: Int, files: Int) -> String {
    guard let name else { return "Syncing…" }
    var s = "Syncing “\(name)”"
    if count > 1 { s += " (\(index) of \(count))" }
    if files == 1 { s += " · 1 file" } else if files > 1 { s += " · \(files) files" }
    return s + "…"
}

#if DEBUG
extension StatsFilter {
    /// The fixture of `transferBlocks` in cross/v250_test.go (real rclone v1.76 output) and what
    /// the Go test expects of it. Run at startup in DEBUG builds only (`--self-check` runs it and quits).
    static func selfCheck() {
        precondition(Partials.matches("a.txt.0123abcd.ocb-part") && !Partials.matches("a.txt.ocb-part") && !Partials.matches("0123abcd.ocb-part")
                     && !Partials.matches("a.txt.0123abcd.partial"), "BisyncResult self-check: partial names")
        let blocks = "2026/11/18 02:23:32 NOTICE: \n" +
            "Transferred:   \t    1.992 MiB / 4.768 MiB, 42%, 1.992 MiB/s, ETA 1s\n" +
            "Checks:                 0 / 0, -, Listed 3\n" +
            "Transferred:            0 / 2, 0%\n" +
            "Elapsed time:         1.0s\n" +
            "Transferring:\n" +
            " * b.bin: 52% / 1.907 MiB, 1019.975 KiB/s, 0s\n" +
            " * sub dir/big, file: v1 (45%).bin: 34% / 2.861 MiB, 1019.990 KiB/s, 1s\n" +
            "\n" +
            "2026/11/18 02:23:35 NOTICE: \n" +
            "Transferred:   \t    4.768 MiB / 4.768 MiB, 100%, 1.192 MiB/s, ETA 0s\n" +
            "Transferred:            1 / 2, 50%\n" +
            "Transferring:\n" +
            " * sub dir/big, file: v1 (45%).bin:100% / 2.861 MiB, 732.420 KiB/s, -\n" +
            "\n" +
            "2026/11/18 02:23:35 NOTICE: f.txt: Can't follow symlink without -L/--copy-links\n" +
            "2026/11/18 02:23:36 NOTICE: \n" +
            "Transferred:            2 / 2, 100%\n" +
            "Elapsed time:         4.7s\n" +
            "\n"
        final class Seen: @unchecked Sendable { var blocks: [[Transfer]] = []; var files: [Int] = [] }
        let seen = Seen()
        let out = OutputBuffer(headMax: 64 << 10, tailMax: 64 << 10)
        let sf = StatsFilter(into: out, folder: "Docs", onTransfers: { seen.blocks.append($0) }, onFiles: { seen.files.append($0) })
        let bytes = Array(blocks.utf8)
        var i = 0
        while i < bytes.count {   // arrives in pieces, split anywhere
            sf.feed(Data(bytes[i..<min(i + 11, bytes.count)]))
            i += 11
        }
        sf.flush()
        precondition(seen.blocks.count == 3 && seen.blocks[0].count == 2 && seen.blocks[1].count == 1 && seen.blocks[2].isEmpty,
                     "StatsFilter self-check: blocks \(seen.blocks)")
        precondition(seen.blocks[0][0] == Transfer(folder: "Docs", name: "b.bin", percent: 52, size: "1.907 MiB", speed: "1019.975 KiB/s", eta: "0s"),
                     "StatsFilter self-check: \(seen.blocks[0][0])")
        precondition(seen.blocks[0][1] == Transfer(folder: "Docs", name: "sub dir/big, file: v1 (45%).bin", percent: 34, size: "2.861 MiB", speed: "1019.990 KiB/s", eta: "1s"),
                     "StatsFilter self-check: \(seen.blocks[0][1])")
        let x = seen.blocks[1][0]
        precondition(x.percent == 100 && x.eta.isEmpty && x.name == "sub dir/big, file: v1 (45%).bin", "StatsFilter self-check: 100% \(x)")
        precondition(seen.files == [0, 1, 2], "StatsFilter self-check: files \(seen.files)")
        precondition(out.string == "2026/11/18 02:23:35 NOTICE: f.txt: Can't follow symlink without -L/--copy-links\n",
                     "StatsFilter self-check: progress blocks leaked into the output: \(out.string)")
        let bare = StatsFilter.parseTransfer(" * name: transferring", folder: "k")
        precondition(bare == Transfer(folder: "k", name: "name", percent: -1, size: "", speed: "", eta: ""), "StatsFilter self-check: bare")
        precondition(StatsFilter.parseTransfer(" * : 5% / 1 B, 1 B/s, 1s", folder: "k") == nil
                     && StatsFilter.parseTransfer("no star: 5% / 1 B, 1 B/s, 1s", folder: "k") == nil, "StatsFilter self-check: bad lines")

        // A listing-only phase: only "Listed N" moves; speed/ETA/elapsed changes alone are not progress.
        func sigs(_ texts: [String]) -> [String] {
            final class P: @unchecked Sendable { var v: [String] = [] }
            let p = P()
            let f = StatsFilter(into: OutputBuffer(headMax: 1 << 10, tailMax: 1 << 10), onProgress: { p.v.append($0) }, onFiles: { _ in })
            for t in texts { f.feed(Data(t.utf8)) }
            f.flush()
            return p.v
        }
        func block(_ listed: Int, _ speed: String, _ elapsed: String) -> String {
            "2026/11/18 02:23:32 NOTICE: \n" +
            "Transferred:   \t    0 B / 0 B, -, \(speed), ETA -\n" +
            "Checks:                 0 / 0, -, Listed \(listed)\n" +
            "Elapsed time:   \(elapsed)\n\n"
        }
        let a = sigs([block(1200, "0 B/s", "1m0.0s"), block(1201, "0 B/s", "1m0.0s")])
        precondition(a.count == 2 && a[0] != a[1] && a[0].contains("Listed:1200"), "StatsFilter self-check: Listed \(a)")
        let b = sigs([block(1200, "0 B/s", "1m0.0s"), block(1200, "5 KiB/s", "2m0.0s")])
        precondition(b.count == 2 && b[0] == b[1], "StatsFilter self-check: speed/elapsed counted as progress \(b)")
        precondition(StatsFilter.counter("Listed 7") == "Listed 7;Listed:7", "StatsFilter self-check: bare Listed")
    }
}
#endif

#if DEBUG
extension BisyncResult {
    /// Cases of the Go app's tests (TestClassifyBisync, TestFileNamesDontDecideTheOutcome).
    /// DEBUG builds only (`--self-check` runs it and quits).
    static func selfCheck() {
        func outcome(_ out: String) -> Outcome { classify(out, timedOut: false).outcome }
        let end = "\nERROR : x.bin: Failed to copy: 502 Bad Gateway\nERROR : Bisync aborted. Error is retryable without --resync due to --resilient mode.\nNOTICE: Failed to bisync: 502 Bad Gateway"
        for name in ["why paths are out of sync, run --resync.txt", "Safety abort: notes.md", "filters file has changed.txt",
                     "Bisync interrupted.txt", "context canceled.log", "Must run --resync.md", "Attempting to gracefully shutdown.txt"] {
            precondition(outcome("2026/12/30 10:00:00 INFO  : \(name): Copied (new)\n2026/12/30 10:00:00 INFO  : - Path1    File is new               - \(name)" + end) == .failed,
                         "BisyncResult self-check: a file name decided: \(name)")
        }
        precondition(outcome("2026/12/30 10:00:00 INFO  : Signal received: interrupt\nNOTICE: Failed to bisync: x") == .interrupted, "BisyncResult self-check: signal")
        let gone = classify("2026/12/30 10:00:00 ERROR : Empty current Path1 listing. Cannot sync to an empty directory: /x.lst" + end, timedOut: false)
        precondition(gone.outcome == .emptySide && gone.side == "Path1", "BisyncResult self-check: emptied side")
        precondition(outcome("ERROR : Bisync critical error: prior lock file found: /x.lck" + end) == .locked, "BisyncResult self-check: lock")
        precondition(outcome("ERROR : Bisync critical error: filters file has changed (must run --resync): /x" + end) == .filtersChanged, "BisyncResult self-check: filters")
        precondition(outcome("ERROR : Bisync critical error: cannot find prior Path1 or Path2 listings, likely due to critical error on prior run" + end) == .needsResync,
                     "BisyncResult self-check: listings lost")
        precondition(outcome("ERROR : Bisync critical error: empty prior Path1 listing: /x.lst" + end) == .needsResync, "BisyncResult self-check: empty listing")
        let killed = classify(Shell.Result(status: 9, output: "x: Failed to copy", stopped: true))
        precondition(killed.outcome == .interrupted && !killed.timeout, "BisyncResult self-check: stopped by the app")
        let drift = classify("ERROR : -  Modtime not equal in listing. Path1: 2026-11-15 10:18:32 +0000 UTC, Path2: 2026-11-15 10:27:49 +0000 UTC - AI thing - copy/notes.md", timedOut: false)
        precondition(drift.outcome == .drift && drift.path == "AI thing - copy/notes.md", "BisyncResult self-check: drift \(drift)")
        precondition(!StatsFilter.isProgress("2026/12/30 10:00:00 INFO  : lock file renewed for 2m0s. New expiration: x") && !StatsFilter.isProgress(" ")
                     && StatsFilter.isProgress("2026/12/30 10:00:00 INFO  : a.txt: Copied (new)"), "BisyncResult self-check: progress")
    }
}
#endif

/// The names rclone downloads files under until they are complete: name.<8 hex digits>.ocb-part.
/// The suffix is our own, so that one left by a run that was cut off can be told from the user's
/// files: it would sync to OpenCloud as a file of its own.
enum Partials {
    static let suffix = ".ocb-part"

    static func matches(_ name: String) -> Bool {
        guard name.hasSuffix(suffix) else { return false }
        let parts = name.dropLast(suffix.count).split(separator: ".", omittingEmptySubsequences: false)
        return parts.count > 1 && parts[parts.count - 1].count == 8 && parts[parts.count - 1].allSatisfy { "0123456789abcdef".contains($0) }
    }

    /// Deletes what cut-off downloads left in `dir`; how many.
    static func remove(in dir: URL) -> Int {
        let fm = FileManager.default
        var n = 0
        guard let e = fm.enumerator(at: dir, includingPropertiesForKeys: [.isRegularFileKey]) else { return 0 }
        for case let u as URL in e where matches(u.lastPathComponent) {
            if (try? u.resourceValues(forKeys: [.isRegularFileKey]))?.isRegularFile == true, (try? fm.removeItem(at: u)) != nil { n += 1 }
        }
        return n
    }
}
