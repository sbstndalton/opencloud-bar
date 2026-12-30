import Foundation

/// Small helpers for running command-line tools.
enum Shell {
    static let path = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

    /// Extra variables for every tool we run (rclone's bearer token command in OIDC mode).
    private static let extraLock = NSLock()
    nonisolated(unsafe) private static var extra: [String: String] = [:]
    static func setExtraEnvironment(_ e: [String: String]) { extraLock.lock(); extra = e; extraLock.unlock() }

    static func environment() -> [String: String] {
        var env = ProcessInfo.processInfo.environment
        env["PATH"] = path
        extraLock.lock(); env.merge(extra) { _, new in new }; extraLock.unlock()
        return env
    }

    struct Result {
        let status: Int32
        let output: String
        var stopped = false   // this app stopped it (AppModel.stopProcess)
    }

    /// Passes a pipe's data to `into` until its end, on a background thread. `group` is left
    /// once everything was passed on, so what a tool wrote just before it exited isn't lost.
    /// Call it only once the tool runs: the pipe of one that never started has no end.
    static func read(_ pipe: Pipe, _ group: DispatchGroup, into: @escaping @Sendable (Data) -> Void) {
        group.enter()
        DispatchQueue.global().async {
            let h = pipe.fileHandleForReading
            while true {
                let d = h.availableData
                if d.isEmpty { break }
                into(d)
            }
            try? h.close()
            group.leave()
        }
    }

    /// Runs a tool to completion off the main thread and returns its exit status and output.
    /// `timeout` stops the process if it runs too long (status is then 124): SIGTERM, and
    /// SIGKILL 5 s later. `outputOnly`: only its standard output, without what it says on
    /// standard error (rclone's notices).
    static func run(_ exe: String, _ args: [String], timeout: TimeInterval? = nil, outputOnly: Bool = false) async -> Result {
        await withCheckedContinuation { cont in
            let p = Process()
            p.executableURL = URL(fileURLWithPath: exe)
            p.arguments = args
            p.environment = environment()
            let pipe = Pipe()
            p.standardOutput = pipe
            p.standardError = outputOnly ? FileHandle.nullDevice : pipe
            let buffer = OutputBuffer()
            let timedOut = Flag()
            let all = DispatchGroup()   // the tool's exit and the end of its output
            all.enter()
            p.terminationHandler = { _ in all.leave() }
            do { try p.run() } catch {
                all.leave()
                cont.resume(returning: Result(status: -1, output: "\(error)"))
                return
            }
            read(pipe, all) { buffer.append($0) }
            all.notify(queue: .global()) {
                cont.resume(returning: Result(status: timedOut.value ? 124 : p.terminationStatus, output: buffer.string))
            }
            if let timeout {
                DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                    guard p.isRunning else { return }
                    timedOut.set()
                    p.terminate()
                    DispatchQueue.global().asyncAfter(deadline: .now() + 5) {
                        if p.isRunning { kill(p.processIdentifier, SIGKILL) }
                    }
                }
            }
        }
    }

    /// Starts a long-running tool and returns the process; `onExit` runs on the main actor.
    /// `extraEnv` is added for this process only (the drive's rc login, kept off the command line).
    static func launch(_ exe: String, _ args: [String], log: URL, extraEnv: [String: String] = [:],
                       onExit: @escaping @MainActor (Int32) -> Void) throws -> Process {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: exe)
        p.arguments = args
        p.environment = environment().merging(extraEnv) { _, new in new }
        let h = try Log.appending(to: log)
        p.standardOutput = h
        p.standardError = h
        p.terminationHandler = { proc in
            try? h.close()
            let s = proc.terminationStatus
            Task { @MainActor in onExit(s) }
        }
        try p.run()
        return p
    }

    /// A free TCP port on 127.0.0.1 (the system picks one; it is closed again right away).
    static func freePort() -> Int? {
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { return nil }
        defer { close(fd) }
        var addr = sockaddr_in()
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = 0
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let ok = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
        }
        guard ok == 0 else { return nil }
        var len = socklen_t(MemoryLayout<sockaddr_in>.size)
        let got = withUnsafeMutablePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &len) }
        }
        guard got == 0 else { return nil }
        return Int(UInt16(bigEndian: addr.sin_port))
    }

    /// True if something is listening on 127.0.0.1:port.
    static func portOpen(_ port: Int) -> Bool {
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { return false }
        defer { close(fd) }
        var addr = sockaddr_in()
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = in_port_t(UInt16(port).bigEndian)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let r = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        return r == 0
    }

    /// True if `url` is currently a mount point (listed by getmntinfo, no blocking stat).
    static func isMounted(_ url: URL) -> Bool { mountSource(url) != nil }

    /// True only for the app's own NFS drive (opencloud.localhost:/, or localhost:/ from rclone
    /// nfsmount before 2.0.1), never another disk mounted at that path.
    static func isDriveMount(_ url: URL) -> Bool {
        guard let s = mountSource(url) else { return false }
        return s.hasPrefix("opencloud.localhost:") || s == "localhost:/"
    }

    /// What is mounted at `url` (e.g. "opencloud.localhost:/", "/dev/disk4s1"), nil if nothing.
    static func mountSource(_ url: URL) -> String? {
        var mnt: UnsafeMutablePointer<statfs>?
        let n = getmntinfo(&mnt, MNT_NOWAIT)
        guard n > 0, let mnt else { return nil }
        let target = url.standardizedFileURL.path
        for i in 0..<Int(n) {
            var m = mnt[i]
            let on = withUnsafePointer(to: &m.f_mntonname) {
                $0.withMemoryRebound(to: CChar.self, capacity: Int(MAXPATHLEN)) { String(cString: $0) }
            }
            guard on == target else { continue }
            return withUnsafePointer(to: &m.f_mntfromname) {
                $0.withMemoryRebound(to: CChar.self, capacity: Int(MAXPATHLEN)) { String(cString: $0) }
            }
        }
        return nil
    }
}

/// Thread-safe byte buffer for collecting process output.
final class OutputBuffer: @unchecked Sendable {
    private var data = Data()
    private var tail = Data()
    private var dropped = false
    private let lock = NSLock()
    /// nil: keep everything. Else keep the first `headMax` bytes and the last `tailMax` (a
    /// bisync at INFO level writes a line per file; how it ended is at the end).
    private let headMax: Int?
    private let tailMax: Int
    init(headMax: Int? = nil, tailMax: Int = 0) { self.headMax = headMax; self.tailMax = tailMax }

    func append(_ d: Data) {
        lock.lock(); defer { lock.unlock() }
        guard let headMax else { data.append(d); return }
        var rest = d
        if data.count < headMax {
            let k = min(headMax - data.count, rest.count)
            data.append(rest.prefix(k))
            rest = rest.dropFirst(k)
        }
        guard !rest.isEmpty else { return }
        tail.append(rest)
        // Trimmed now and then, not on every line.
        if tail.count > 2 * tailMax { tail = Data(tail.suffix(tailMax)); dropped = true }
    }
    var string: String {
        lock.lock(); defer { lock.unlock() }
        let cut = dropped || (headMax != nil && tail.count > tailMax)
        return String(decoding: data, as: UTF8.self) + (cut ? "\n[…]\n" : "")
            + String(decoding: cut ? tail.suffix(tailMax) : tail, as: UTF8.self)
    }
}

/// Appends to a log file as output arrives, and starts a new file (the old one becomes .1)
/// when it passes 5 MB, also in the middle of a long sync.
final class LogStream: @unchecked Sendable {
    private let url: URL
    private var handle: FileHandle?
    private var size = 0
    private let lock = NSLock()
    static let max = 5_000_000

    init(_ url: URL) {
        self.url = url
        open()
    }

    private func open() {
        let fm = FileManager.default
        if let s = (try? fm.attributesOfItem(atPath: url.path))?[.size] as? Int, s > Self.max { rotate() }
        if !fm.fileExists(atPath: url.path) { fm.createFile(atPath: url.path, contents: nil, attributes: [.posixPermissions: 0o600]) }
        chmod(url.path, 0o600)
        handle = try? FileHandle(forWritingTo: url)
        size = Int((try? handle?.seekToEnd()) ?? 0)
    }

    private func rotate() {
        try? handle?.close()
        handle = nil
        let old = url.appendingPathExtension("1")
        try? FileManager.default.removeItem(at: old)
        try? FileManager.default.moveItem(at: url, to: old)
    }

    func write(_ d: Data) {
        lock.lock(); defer { lock.unlock() }
        if size + d.count > Self.max { rotate(); open() }
        try? handle?.write(contentsOf: d)
        size += d.count
    }

    func close() { lock.lock(); try? handle?.close(); handle = nil; lock.unlock() }
}

/// Thread-safe one-way boolean.
final class Flag: @unchecked Sendable {
    private var v = false
    private let lock = NSLock()
    func set() { lock.lock(); v = true; lock.unlock() }
    var value: Bool { lock.lock(); defer { lock.unlock() }; return v }
}

enum Log {
    /// One writer at a time (tasks, rclone callbacks and the main thread all log), so lines
    /// never interleave and a rotation never races an append. The formatter is reused under it.
    private static let lock = NSLock()
    nonisolated(unsafe) private static let stamper = ISO8601DateFormatter()

    static func url(_ name: String) -> URL {
        Config.makePrivateDir(Config.logURL)
        return Config.logURL.appendingPathComponent(name)
    }

    static func append(_ text: String, to url: URL) {
        guard !text.isEmpty else { return }
        lock.lock(); defer { lock.unlock() }
        appendLocked(text, to: url)
    }

    private static func appendLocked(_ text: String, to url: URL) {
        rotate(url)
        let fm = FileManager.default
        if !fm.fileExists(atPath: url.path) {
            fm.createFile(atPath: url.path, contents: nil, attributes: [.posixPermissions: 0o600])
        }
        if let h = try? FileHandle(forWritingTo: url) {
            h.seekToEndOfFile(); h.write(Data(text.utf8)); try? h.close()
        }
    }

    static func line(_ text: String, to name: String = "app.log") {
        let u = url(name)
        lock.lock(); defer { lock.unlock() }
        appendLocked("\(stamper.string(from: Date())) \(text)\n", to: u)
    }

    /// A handle for a tool that writes its log itself (the drive's rclone). It appends whatever
    /// happens to the file, so the log can be emptied while the tool runs.
    static func appending(to url: URL) throws -> FileHandle {
        lock.lock(); defer { lock.unlock() }
        rotate(url)
        let fd = open(url.path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0o600)
        guard fd >= 0 else { throw AuthError.message("couldn't open \(url.path)") }
        return FileHandle(fileDescriptor: fd, closeOnDealloc: true)
    }

    /// Keeps a log that a running tool holds open under ~5 MB: its text is copied to .1 and the
    /// file is emptied in place.
    static func trimOpen(_ url: URL) {
        lock.lock(); defer { lock.unlock() }
        let fm = FileManager.default
        guard let size = (try? fm.attributesOfItem(atPath: url.path))?[.size] as? Int, size > 5_000_000 else { return }
        let old = url.appendingPathExtension("1")
        try? fm.removeItem(at: old)
        guard (try? fm.copyItem(at: url, to: old)) != nil else { return }
        truncate(url.path, 0)
    }

    /// Keep logs under ~5 MB by moving a full log to .1.
    private static func rotate(_ url: URL) {
        guard let size = (try? FileManager.default.attributesOfItem(atPath: url.path))?[.size] as? Int,
              size > 5_000_000 else { return }
        let old = url.appendingPathExtension("1")
        try? FileManager.default.removeItem(at: old)
        try? FileManager.default.moveItem(at: url, to: old)
    }
}
