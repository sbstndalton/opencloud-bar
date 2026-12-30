import Foundation

/// Deletions a merge would undo. A merge (`bisync --resync --resync-mode newer`: Repair, the
/// merge after an excludes change) keeps every file found on either side, so a file deleted on
/// one side since the last good sync comes back from the other. bisync's listings in the work
/// folder (`*.path1.lst` for this Mac, `*.path2.lst` for OpenCloud) say what both sides held
/// after that sync; comparing them with both sides now finds those deletions.
/// Same rules as cross/pending.go.
struct ListEntry: Equatable {
    var size: Int64
    var mod: Date
    var dir: Bool
}

struct PendingDeletions: Equatable {
    var local: [String] = []       // deleted on this Mac, still in OpenCloud
    var remote: [String] = []      // deleted in OpenCloud, still on this Mac
    var localDirs: [String] = []   // top-most folders deleted on this Mac, still in OpenCloud
    var remoteDirs: [String] = []
    var changed = 0                // deleted on one side, changed on the other since: they come back

    var count: Int { local.count + remote.count }

    func sample(_ n: Int) -> [String] { Array((local + remote).sorted().prefix(n)) }

    /// What a merge would do with them, for the Repair confirmation; "" when nothing.
    var text: String {
        let n = count
        guard n > 0 else { return "" }
        let where_ = remote.isEmpty ? " on this Mac" : local.isEmpty ? " in OpenCloud" : ""
        var s = "\(n) \(n == 1 ? "file" : "files") deleted\(where_) since the last good sync will come back"
        let ex = sample(3)
        if !ex.isEmpty { s += " (" + ex.joined(separator: ", ") + (n > ex.count ? ", …" : "") + ")" }
        return s
    }
}

enum Pending {
    enum Failure: Error, LocalizedError {
        case text(String)
        var errorDescription: String? { if case .text(let s) = self { return s }; return nil }
    }

    // "<flags> <size> <hash> <id> <modtime> <quoted name>", as rclone writes it.
    private static let lineRE = try! NSRegularExpression(pattern: #"^(\S)\s+(-?\d+) (\S+) (\S+) (\S+) (".*")$"#)

    /// rclone's listing times ("…T14:37:47.608870658+0000") and lsjson's (RFC 3339). Read by
    /// hand: a listing has one per file, and a DateFormatter takes far longer than the rest.
    static func parseTime(_ s: String) -> Date? {
        let b = Array(s.utf8)
        /// The `n` digits at `i`.
        func num(_ i: Int, _ n: Int) -> Int? {
            guard i + n <= b.count else { return nil }
            var v = 0
            for c in b[i..<i + n] {
                guard c >= 48, c <= 57 else { return nil }
                v = v * 10 + Int(c - 48)
            }
            return v
        }
        func at(_ i: Int, _ c: Unicode.Scalar) -> Bool { i < b.count && b[i] == UInt8(ascii: c) }
        guard let y = num(0, 4), at(4, "-"), let mo = num(5, 2), at(7, "-"), let d = num(8, 2), at(10, "T"),
              let h = num(11, 2), at(13, ":"), let mi = num(14, 2), at(16, ":"), let sec = num(17, 2),
              (1...12).contains(mo), (1...31).contains(d), h < 24, mi < 60, sec < 61 else { return nil }
        var i = 19
        var frac = 0.0
        if at(i, ".") {
            i += 1
            var unit = 0.1
            let from = i
            while let v = num(i, 1) { frac += Double(v) * unit; unit /= 10; i += 1 }
            if i == from { return nil }
        }
        var zone = 0
        if at(i, "Z") { i += 1 } else {
            guard at(i, "+") || at(i, "-") else { return nil }
            let sign = at(i, "-") ? -1 : 1
            guard let zh = num(i + 1, 2) else { return nil }
            i += at(i + 3, ":") ? 4 : 3
            guard let zm = num(i, 2) else { return nil }
            i += 2
            zone = sign * (zh * 3600 + zm * 60)
        }
        guard i == b.count else { return nil }
        // Days since 1970-01-01 (the usual count with March as the first month).
        let yy = mo <= 2 ? y - 1 : y
        let doy = (153 * (mo + (mo > 2 ? -3 : 9)) + 2) / 5 + d - 1
        let days = 365 * yy + yy / 4 - yy / 100 + yy / 400 + doy - 719_468
        return Date(timeIntervalSince1970: Double(days * 86400 + h * 3600 + mi * 60 + sec - zone) + frac)
    }

    /// Undoes Go's %q (strconv.Quote): the escapes it writes.
    static func unquote(_ q: String) -> String? {
        let b = Array(q.utf8)
        guard b.count >= 2, b.first == UInt8(ascii: "\""), b.last == UInt8(ascii: "\"") else { return nil }
        var out: [UInt8] = []
        var i = 1
        let end = b.count - 1
        func hex(_ n: Int) -> UInt32? {
            guard i + n <= end, let v = UInt32(String(decoding: b[i..<i + n], as: UTF8.self), radix: 16) else { return nil }
            i += n
            return v
        }
        while i < end {
            let c = b[i]; i += 1
            if c == UInt8(ascii: "\"") { return nil }
            guard c == UInt8(ascii: "\\") else { out.append(c); continue }
            guard i < end else { return nil }
            let e = b[i]; i += 1
            switch e {
            case UInt8(ascii: "a"): out.append(7)
            case UInt8(ascii: "b"): out.append(8)
            case UInt8(ascii: "f"): out.append(12)
            case UInt8(ascii: "n"): out.append(10)
            case UInt8(ascii: "r"): out.append(13)
            case UInt8(ascii: "t"): out.append(9)
            case UInt8(ascii: "v"): out.append(11)
            case UInt8(ascii: "\\"), UInt8(ascii: "\""), UInt8(ascii: "'"): out.append(e)
            case UInt8(ascii: "x"):
                guard let v = hex(2) else { return nil }
                out.append(UInt8(v))
            case UInt8(ascii: "u"), UInt8(ascii: "U"):
                guard let v = hex(e == UInt8(ascii: "u") ? 4 : 8), let sc = Unicode.Scalar(v) else { return nil }
                out.append(contentsOf: Array(String(Character(sc)).utf8))
            case UInt8(ascii: "0")...UInt8(ascii: "7"):
                guard i + 2 <= end, let v = UInt8(String(decoding: b[(i - 1)..<(i + 2)], as: UTF8.self), radix: 8) else { return nil }
                i += 2
                out.append(v)
            default: return nil
            }
        }
        return String(decoding: out, as: UTF8.self)
    }

    /// A bisync listing. A line it can't read fails the whole listing: one only partly
    /// understood must not count the rest as deleted.
    static func parseListing(_ text: String) throws -> [String: ListEntry] {
        var out: [String: ListEntry] = [:]
        for raw in text.components(separatedBy: "\n") {
            let line = raw.hasSuffix("\r") ? String(raw.dropLast()) : raw
            if line.isEmpty || line.hasPrefix("#") { continue }
            let ns = line as NSString
            guard let m = lineRE.firstMatch(in: line, range: NSRange(location: 0, length: ns.length)),
                  let name = unquote(ns.substring(with: m.range(at: 6))),
                  let mod = parseTime(ns.substring(with: m.range(at: 5))) else {
                throw Failure.text("unreadable listing line \(line)")
            }
            out[name] = ListEntry(size: Int64(ns.substring(with: m.range(at: 2))) ?? 0, mod: mod,
                                  dir: ns.substring(with: m.range(at: 1)) == "d")
        }
        return out
    }

    /// The folder's last listings (this Mac's, OpenCloud's): the newest pair in the work folder.
    static func findListings(_ work: URL) -> (URL, URL)? {
        let fm = FileManager.default
        var best: (URL, URL, Date)?
        for name in (try? fm.contentsOfDirectory(atPath: work.path)) ?? [] where name.hasSuffix(".path1.lst") {
            let p1 = work.appendingPathComponent(name)
            let p2 = work.appendingPathComponent(String(name.dropLast(".path1.lst".count)) + ".path2.lst")
            guard fm.fileExists(atPath: p2.path),
                  let t = (try? fm.attributesOfItem(atPath: p1.path))?[.modificationDate] as? Date else { continue }
            if best == nil || t > best!.2 { best = (p1, p2, t) }
        }
        return best.map { ($0.0, $0.1) }
    }

    /// The file in the work folder that says which local folder the sync history is about.
    static let localPathFile = "local.txt"

    /// Why the folder's listings can't be compared with both sides now (nil if they can): they
    /// are from another server or account, or another local folder. Everything missing there
    /// would then look deleted, and keeping it deleted would move the user's files away.
    static func historyProblem(work: URL, identity: String, local: URL) -> String? {
        func exists(_ name: String) -> Bool { FileManager.default.fileExists(atPath: work.appendingPathComponent(name).path) }
        if (try? String(contentsOf: work.appendingPathComponent("server.txt"), encoding: .utf8)) != identity {
            return "the sync history is from another server or account"
        }
        if let was = try? String(contentsOf: work.appendingPathComponent(localPathFile), encoding: .utf8), was != local.path {
            return "the sync history is from another folder on this Mac"
        }
        if exists(localPathFile), !exists(emptyFile), listingsEmpty(work) {
            return "the sync history was lost"   // deletions can't be told from it
        }
        return nil   // no local.txt: from before 2.8
    }

    /// Copies the listings of a good sync over the older ones that rclone's --recover goes back to
    /// after a run that was cut off. rclone itself keeps none after a merge, and otherwise the ones
    /// from a sync earlier: files deleted or excluded since would then look different from what
    /// they are.
    static func keepGoodListings(_ work: URL) {
        guard let (p1, p2) = findListings(work) else { return }
        for p in [p1, p2] {
            guard let data = try? Data(contentsOf: p) else { continue }
            try? data.write(to: work.appendingPathComponent(p.lastPathComponent + "-old"), options: .atomic)
            try? data.write(to: work.appendingPathComponent(p.lastPathComponent + "-good"), options: .atomic)   // ours: rclone never touches it
        }
    }

    /// Puts the last good sync's listings back after rclone was killed: it may have been writing
    /// them, and half a listing looks like files that appeared or went.
    static func restoreGoodListings(_ work: URL) {
        for n in (try? FileManager.default.contentsOfDirectory(atPath: work.path)) ?? [] where n.hasSuffix(".lst-good") {
            guard let data = try? Data(contentsOf: work.appendingPathComponent(n)) else { continue }
            let name = String(n.dropLast("-good".count))
            try? data.write(to: work.appendingPathComponent(name + "-old"), options: .atomic)
            try? data.write(to: work.appendingPathComponent(name), options: .atomic)
        }
    }

    /// In the work folder after a sync that ended with nothing on either side.
    private static let emptyFile = "empty"

    /// After each good sync: notes whether the folder is empty.
    static func noteEmpty(_ work: URL) {
        let u = work.appendingPathComponent(emptyFile)
        if listingsEmpty(work) { FileManager.default.createFile(atPath: u.path, contents: nil) } else { try? FileManager.default.removeItem(at: u) }
    }

    /// The folder was empty on both sides at its last good sync. The note says so, not the
    /// listings: after a sync that was cut off, rclone goes back to older ones, and those can be
    /// from before the folder held anything. (Before 2.8 there is no note, and no local.txt.)
    static func emptyHistory(_ work: URL) -> Bool {
        let fm = FileManager.default
        guard fm.fileExists(atPath: work.appendingPathComponent(localPathFile).path) else { return listingsEmpty(work) }
        return fm.fileExists(atPath: work.appendingPathComponent(emptyFile).path)
    }

    /// The folder's last listings are there and hold nothing, on either side.
    private static func listingsEmpty(_ work: URL) -> Bool {
        guard let (p1, p2) = findListings(work) else { return false }
        return [p1, p2].allSatisfy { p in
            guard let size = (try? FileManager.default.attributesOfItem(atPath: p.path))?[.size] as? Int, size <= 1024,   // one header line
                  let text = try? String(contentsOf: p, encoding: .utf8) else { return false }
            return (try? parseListing(text))?.isEmpty == true
        }
    }

    /// Unchanged since the listing: size, and the time to the second (WebDAV keeps seconds).
    static func same(_ a: ListEntry, _ b: ListEntry) -> Bool {
        a.size == b.size && abs(a.mod.timeIntervalSince(b.mod)) <= 1
    }

    static func topDirs(_ dirs: [String]) -> [String] {
        var out: [String] = []
        for d in dirs.sorted() where !(out.last.map { d.hasPrefix($0 + "/") } ?? false) { out.append(d) }
        return out
    }

    /// The deletions a merge would undo. last1/last2: the last listings; now1/now2: both sides now.
    static func compare(last1: [String: ListEntry], last2: [String: ListEntry],
                        now1: [String: ListEntry], now2: [String: ListEntry]) throws -> PendingDeletions {
        func files(_ m: [String: ListEntry]) -> Int { m.values.filter { !$0.dir }.count }
        // An emptied side is a missing disk or a vanished server folder, not deletions.
        if files(now1) == 0 && files(last1) > 0 { throw Failure.text("this Mac's copy is empty") }
        if files(now2) == 0 && files(last2) > 0 { throw Failure.text("the copy in OpenCloud is empty") }
        var p = PendingDeletions()
        func side(_ lastGone: [String: ListEntry], _ lastOther: [String: ListEntry],
                  _ nowGone: [String: ListEntry], _ nowOther: [String: ListEntry]) -> ([String], [String]) {
            var gone: [String] = [], dirs: [String] = []
            for (name, was) in lastGone where nowGone[name] == nil {
                guard let cur = nowOther[name], cur.dir == was.dir else { continue }   // gone on both sides
                if was.dir { dirs.append(name); continue }
                if let old = lastOther[name], same(cur, old) { gone.append(name) } else { p.changed += 1 }
            }
            return (gone.sorted(), topDirs(dirs))
        }
        (p.local, p.localDirs) = side(last1, last2, now1, now2)
        (p.remote, p.remoteDirs) = side(last2, last1, now2, now1)
        return p
    }

    /// Keeps the deletions the user saw and agreed to (found again now).
    static func approvedOnly(_ now: PendingDeletions, seen: PendingDeletions) -> PendingDeletions {
        func keep(_ a: [String], _ b: [String]) -> [String] { let s = Set(b); return a.filter { s.contains($0) } }
        return PendingDeletions(local: keep(now.local, seen.local), remote: keep(now.remote, seen.remote),
                                localDirs: keep(now.localDirs, seen.localDirs), remoteDirs: keep(now.remoteDirs, seen.remoteDirs))
    }

    private struct LsjsonEntry: Decodable {
        let Path: String
        let Size: Int64
        let ModTime: String
        let IsDir: Bool
    }

    static func parseLsjson(_ data: Data) throws -> [String: ListEntry] {
        var m: [String: ListEntry] = [:]
        for e in try JSONDecoder().decode([LsjsonEntry].self, from: data) {
            guard let t = parseTime(e.ModTime) else { throw Failure.text("unreadable time \(e.ModTime)") }
            m[e.Path] = ListEntry(size: e.Size, mod: t, dir: e.IsDir)
        }
        return m
    }

    /// How long one side's listing may take before it is stopped.
    static let listTimeout: TimeInterval = 3 * 3600

    /// One side as it is now, with the folder's excludes (stdout only: rclone's notices go elsewhere).
    /// Cancelling the task stops the listing (SIGTERM, then SIGKILL after 5 s).
    static func listNow(rclone: String, filters: URL, target: String, checkers: Int = 12) async throws -> [String: ListEntry] {
        let ref = ProcRef()
        let (status, out, err): (Int32, Data, Data) = await withTaskCancellationHandler {
            await withCheckedContinuation { cont in
                DispatchQueue.global().async {
                    let p = Process()
                    p.executableURL = URL(fileURLWithPath: rclone)
                    p.arguments = ["lsjson", "-R", "--no-mimetype", "--checkers", String(checkers), "--color", "NEVER",
                                   "--filter-from", filters.path, target]
                    p.environment = Shell.environment()
                    let o = Pipe(), e = Pipe()
                    p.standardOutput = o
                    p.standardError = e
                    let errData = Box()
                    if let failure = ref.start(p) {
                        cont.resume(returning: (-1, Data(), Data(failure.utf8))); return
                    }
                    DispatchQueue.global().async {
                        errData.set(e.fileHandleForReading.readDataToEndOfFile())
                        try? e.fileHandleForReading.close()
                    }
                    // A large folder over WebDAV can take well over half an hour to list.
                    let timeout = DispatchWorkItem { ref.stop() }
                    DispatchQueue.global().asyncAfter(deadline: .now() + listTimeout, execute: timeout)
                    let data = o.fileHandleForReading.readDataToEndOfFile()
                    try? o.fileHandleForReading.close()
                    p.waitUntilExit()
                    timeout.cancel()
                    ref.finished()
                    cont.resume(returning: (p.terminationStatus, data, errData.get()))
                }
            }
        } onCancel: {
            ref.stop()
        }
        try Task.checkCancellation()
        guard status == 0 else {
            let last = String(decoding: err, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                .components(separatedBy: "\n").last ?? ""
            throw Failure.text("couldn't list \(target): \(last)")
        }
        return try parseLsjson(out)
    }

    /// The running listing, for cancellation from another thread.
    private final class ProcRef: @unchecked Sendable {
        private let lock = NSLock()
        private var p: Process?
        private var cancelled = false
        private var done = false

        /// Runs `proc` unless already cancelled; nil if it runs, else why not.
        func start(_ proc: Process) -> String? {
            lock.lock(); defer { lock.unlock() }
            guard !cancelled else { return "cancelled" }
            do { try proc.run() } catch { return "\(error)" }
            p = proc
            return nil
        }

        func finished() { lock.lock(); done = true; p = nil; lock.unlock() }

        /// SIGTERM now, SIGKILL in 5 s if it is still running.
        func stop() {
            lock.lock()
            cancelled = true
            let proc = done ? nil : p
            lock.unlock()
            guard let proc, proc.isRunning else { return }
            proc.terminate()
            let pid = proc.processIdentifier
            DispatchQueue.global().asyncAfter(deadline: .now() + 5) { [weak self] in
                guard let self else { return }
                self.lock.lock(); let still = !self.done; self.lock.unlock()
                if still, proc.isRunning { kill(pid, SIGKILL) }
            }
        }
    }

    private final class Box: @unchecked Sendable {
        private let lock = NSLock()
        private var d = Data()
        private let done = DispatchSemaphore(value: 0)
        func set(_ v: Data) { lock.lock(); d = v; lock.unlock(); done.signal() }
        func get() -> Data { done.wait(); lock.lock(); defer { lock.unlock() }; return d }
    }

    /// Checks one folder: its last listings against both sides now.
    static func check(rclone: String, work: URL, filters: URL, local: URL, remote: String, checkers: Int = 12) async throws -> PendingDeletions {
        guard let (p1, p2) = findListings(work) else { throw Failure.text("no sync history to compare with") }
        let last1 = try parseListing(try String(contentsOf: p1, encoding: .utf8))
        let last2 = try parseListing(try String(contentsOf: p2, encoding: .utf8))
        // Both sides are listed at once: the server's listing is the slow one. If either fails,
        // the group cancels the other, which stops its rclone instead of waiting for it.
        let (n1, n2) = try await withThrowingTaskGroup(of: (Int, [String: ListEntry]).self) { g in
            g.addTask { (1, try await listNow(rclone: rclone, filters: filters, target: local.path, checkers: checkers)) }
            g.addTask { (2, try await listNow(rclone: rclone, filters: filters, target: remote, checkers: checkers)) }
            var n1: [String: ListEntry] = [:], n2: [String: ListEntry] = [:]
            for try await (side, m) in g { if side == 1 { n1 = m } else { n2 = m } }
            return (n1, n2)
        }
        return try compare(last1: last1, last2: last2, now1: n1, now2: n2)
    }

    /// Carries the deletions across before a merge: each file deleted on one side is moved from
    /// the other side into that side's backups (<stamp>-deleted), so the merge has nothing to
    /// bring back and the file can still be restored. Then the deleted folders go, if empty.
    static func apply(_ p: PendingDeletions, rclone: String, work: URL, local: URL, remote: String,
                      localBackup: URL, remoteBackup: String) async throws {
        func move(_ names: [String], from: String, to: String) async throws {
            let list = names.filter { !$0.contains("\n") && !$0.contains("\r") }   // can't be listed: it comes back
            guard !list.isEmpty else { return }
            let file = work.appendingPathComponent("deletions.txt")
            try (list.joined(separator: "\n") + "\n").write(to: file, atomically: true, encoding: .utf8)
            defer { try? FileManager.default.removeItem(at: file) }
            let r = await Shell.run(rclone, ["move", from, to, "--files-from-raw", file.path, "--no-traverse", "--log-level", "INFO"], timeout: 3600)
            if r.status != 0 {
                throw Failure.text(r.output.trimmingCharacters(in: .whitespacesAndNewlines).components(separatedBy: "\n").last ?? "rclone move failed")
            }
        }
        do { try await move(p.local, from: remote, to: remoteBackup) } catch {
            throw Failure.text("couldn't remove the files deleted on this Mac from OpenCloud: \(error.localizedDescription)")
        }
        do { try await move(p.remote, from: local.path, to: localBackup.path) } catch {
            throw Failure.text("couldn't remove the files deleted in OpenCloud from this Mac: \(error.localizedDescription)")
        }
        // Only empty folders go (rmdirs never removes a file).
        for d in p.localDirs { _ = await Shell.run(rclone, ["rmdirs", remote + "/" + d], timeout: 600) }
        for d in p.remoteDirs { _ = await Shell.run(rclone, ["rmdirs", local.appendingPathComponent(d).path], timeout: 600) }
    }

    /// The needs-repair reason of a folder parked because its excludes changed (2.7.1, or a
    /// filters file edited by hand).
    static func isExcludesReason(_ r: String) -> Bool { r.hasPrefix("the excludes changed") }
}

#if DEBUG
extension Pending {
    /// The cases of cross/pending_test.go. DEBUG builds only (`--self-check` runs it and quits).
    static func selfCheck() {
        let listing = "# bisync listing v1 from 2026-12-01T14:37:47.667514000+0000\n" +
            "d       -1 - - 2026-12-01T14:37:47.611275989+0000 \"empty\"\n" +
            "d       -1 - - 2026-12-01T14:37:47.608944116+0000 \"sub\"\n" +
            "-        2 - - 2026-12-01T14:37:47.608991991+0000 \"sub/we\\\"ird name.txt\"\n" +
            "-        3 md5:abc - 2026-12-01T14:37:47.608870658+0000 \"x.txt\"\n" +
            "-  1234567 - - 2026-12-01T14:37:47.000000000-0500 \"ünï/ça va.txt\"\n"
        let m = try! parseListing(listing)
        precondition(m.count == 5, "Pending self-check: entries \(m)")
        precondition(m["sub/we\"ird name.txt"]?.size == 2 && m["sub"]?.dir == true && m["empty"]?.dir == true, "Pending self-check: names")
        precondition(m["ünï/ça va.txt"]?.size == 1234567, "Pending self-check: unicode")
        precondition(m["ünï/ça va.txt"]!.mod == parseTime("2026-12-01T19:37:47Z")!, "Pending self-check: zone")
        precondition(abs(m["x.txt"]!.mod.timeIntervalSince(parseTime("2026-12-01T14:37:47.608870658Z")!)) < 0.001
                     && parseTime("2026-12-01T09:37:47.6-05:00") != nil, "Pending self-check: times")
        precondition(parseTime("1970-01-01T00:00:00Z") == Date(timeIntervalSince1970: 0)
                     && parseTime("2024-02-29T23:59:59+0530") == Date(timeIntervalSince1970: 1_709_231_399)
                     && parseTime("2000-03-01T00:00:00Z") == Date(timeIntervalSince1970: 951_868_800), "Pending self-check: calendar")
        precondition(["", "2026-12-01", "2026-13-01T00:00:00Z", "2026-12-01T14:37:47", "2026-12-01T14:37:47.Z",
                      "2026-12-01T14:37:47Zx", "2026-12-01T14:37:47+05"].allSatisfy { parseTime($0) == nil }, "Pending self-check: bad times")
        precondition((try? parseListing("- garbage\n")) == nil, "Pending self-check: bad line")
        precondition(unquote(#""a\tb\\c\x41\u00e9\U0001F600\101""#) == "a\tb\\cAé😀A" && unquote(#""bad"x""#) == nil, "Pending self-check: unquote")

        let base = parseTime("2026-12-01T10:00:00Z")!
        func lst(_ e: [(String, Int)]) -> [String: ListEntry] {
            var out: [String: ListEntry] = [:]
            for (n, v) in e {
                out[n] = v < 0 ? ListEntry(size: -1, mod: base, dir: true) : ListEntry(size: Int64(v), mod: base + Double(v * 60), dir: false)
            }
            return out
        }
        let last = lst([("a.txt", 1), ("b.txt", 2), ("c.txt", 3), ("d.txt", 4), ("old", -1), ("old/x", 5), ("old/in", -1), ("old/in/y", 6), ("keep.txt", 9)])
        let now1 = lst([("b.txt", 2), ("d.txt", 4), ("keep.txt", 9)])
        let now2 = lst([("a.txt", 1), ("c.txt", 30), ("old", -1), ("old/x", 5), ("old/in", -1), ("old/in/y", 6), ("keep.txt", 9)])
        let p = try! compare(last1: last, last2: last, now1: now1, now2: now2)
        precondition(p.local == ["a.txt", "old/in/y", "old/x"] && p.remote == ["b.txt", "d.txt"], "Pending self-check: \(p)")
        precondition(p.localDirs == ["old"] && p.remoteDirs.isEmpty && p.changed == 1 && p.count == 5, "Pending self-check: dirs \(p)")
        precondition(p.text.hasPrefix("5 files deleted since the last good sync will come back (a.txt, b.txt, d.txt, …)"), "Pending self-check: \(p.text)")
        var near = lst([("a.txt", 1), ("z", 2)])
        near["a.txt"]!.mod += 0.9
        let one = try! compare(last1: lst([("a.txt", 1), ("z", 2)]), last2: lst([("a.txt", 1), ("z", 2)]), now1: lst([("z", 2)]), now2: near)
        precondition(one.text == "1 file deleted on this Mac since the last good sync will come back (a.txt)", "Pending self-check: \(one.text)")
        precondition((try! compare(last1: last, last2: last, now1: last, now2: last)) == PendingDeletions(), "Pending self-check: clean")
        precondition((try? compare(last1: last, last2: last, now1: lst([("old", -1)]), now2: last)) == nil
                     && (try? compare(last1: last, last2: last, now1: last, now2: [:])) == nil, "Pending self-check: emptied side")
        let ap = approvedOnly(PendingDeletions(local: ["a", "new"], remote: ["b"], localDirs: ["d"]), seen: PendingDeletions(local: ["a"], remote: ["b", "gone"]))
        precondition(ap.local == ["a"] && ap.remote == ["b"] && ap.localDirs.isEmpty, "Pending self-check: approved")
        let js = Data(#"[{"Path":"a b","Name":"a b","Size":3,"ModTime":"2026-12-01T10:00:00.5+01:00","IsDir":false}]"#.utf8)
        precondition((try? parseLsjson(js))?["a b"]?.size == 3, "Pending self-check: lsjson")
        precondition(isExcludesReason("the excludes changed, so the sync history must start over; choose Repair")
                     && !isExcludesReason("sync history is out of date"), "Pending self-check: reason")

        let fm = FileManager.default
        let work = fm.temporaryDirectory.appendingPathComponent("ocb-check-\(UUID().uuidString)")
        defer { try? fm.removeItem(at: work) }
        try! fm.createDirectory(at: work, withIntermediateDirectories: true)
        func put(_ name: String, _ text: String) { try! text.write(to: work.appendingPathComponent(name), atomically: true, encoding: .utf8) }
        let here = URL(fileURLWithPath: "/Users/sam/OpenCloud/Docs")
        precondition(historyProblem(work: work, identity: "a", local: here) != nil, "Pending self-check: no server.txt")
        put("server.txt", "a")
        precondition(historyProblem(work: work, identity: "a", local: here) == nil, "Pending self-check: before 2.8")
        precondition(historyProblem(work: work, identity: "b", local: here) != nil, "Pending self-check: other server")
        put(localPathFile, "/Volumes/Old/Docs")
        precondition(historyProblem(work: work, identity: "a", local: here) != nil, "Pending self-check: other folder")
        put(localPathFile, here.path)
        precondition(historyProblem(work: work, identity: "a", local: here) == nil, "Pending self-check: same folder")
        precondition(!emptyHistory(work), "Pending self-check: no history")
        try? fm.removeItem(at: work.appendingPathComponent(localPathFile))
        put("x.path1.lst", "# bisync listing v1 from 2026-12-01T14:37:47.667514000+0000\n")
        put("x.path2.lst", "# bisync listing v1 from 2026-12-01T14:37:47.667514000+0000\n")
        precondition(emptyHistory(work), "Pending self-check: empty history")
        put("x.path2.lst", "- 3 - - 2026-12-01T14:37:47.608870658+0000 \"x.txt\"\n")
        precondition(!emptyHistory(work), "Pending self-check: one side has a file")
        noteEmpty(work); put(localPathFile, here.path)
        put("x.path2.lst", "# bisync listing v1 from 2026-12-01T14:37:47.667514000+0000\n")   // rclone went back to an old one
        precondition(!emptyHistory(work) && historyProblem(work: work, identity: "a", local: here) != nil, "Pending self-check: only the note counts")
        noteEmpty(work)
        precondition(emptyHistory(work), "Pending self-check: noted as empty")
    }
}
#endif
