// The tests of FleetCore: swift run fleet-core-checks exits 1 if one fails.
import Darwin
import FleetCore
import Foundation

var failures = 0

func check(_ ok: Bool, _ what: @autoclosure () -> String, line: Int = #line) {
    if !ok {
        failures += 1
        print("line \(line): \(what())")
    }
}

// Addresses: https, with a host, and nothing that needs quoting.
for (given, want) in [
    ("https://fleet.example.org", "https://fleet.example.org"),
    ("https://fleet.example.org/", "https://fleet.example.org"),
    ("https://fleet.example.org:8443/fleet", "https://fleet.example.org:8443/fleet"),
] {
    check(fleetAddress(given) == want, "\(given): \(String(describing: fleetAddress(given)))")
}
for given in [
    "", "fleet.example.org", "http://fleet.example.org", "HTTPS://fleet.example.org", "file:///etc/passwd", "https://",
    "https://user@fleet.example.org", "https://fleet.example.org/?x=1", "https://fleet.example.org/#x",
    "https://fleet.example.org/a b", "https://fleet.example.org/'$(id)'", "https://fleet.example.org/\"",
    "https://fleet.example.org/\\", "https://fleet.example.org/\n", "https://fleet.example.org/%27", "javascript:alert(1)",
] {
    check(fleetAddress(given) == nil, "accepted \(given)")
}

// Links of the Add a machine page.
func link(_ s: String) -> URL { URL(string: s)! }
check(connectLink(link("htc-fleet://connect?service=https%3A%2F%2Ffleet.example.org")) == .success("https://fleet.example.org"), "encoded")
check(connectLink(link("htc-fleet://connect?service=https://fleet.example.org/")) == .success("https://fleet.example.org"), "plain")
check(connectLink(link("HTC-FLEET://Connect/?service=https://fleet.example.org")) == .success("https://fleet.example.org"), "case")
check(connectLink(connectLinkFor("https://fleet.example.org")!) == .success("https://fleet.example.org"), "round trip")
for s in [
    "htc-fleet://connect?service=http://fleet.example.org", "htc-fleet://connect?service=https://u@fleet.example.org",
    "htc-fleet://connect?service=https%3A%2F%2Ffleet.example.org%2F%27%24(id)",
] {
    if case .success(let a) = connectLink(link(s)) { check(false, "\(s) gave \(a)") }
    if case .failure(let e) = connectLink(link(s)) { check(e.message.contains("cannot be used"), "\(s): \(e.message)") }
}
for s in [
    "htc-fleet://enroll?service=https://fleet.example.org", "https://connect?service=https://fleet.example.org",
    "htc-fleet://connect", "htc-fleet://connect?service=https://a.org&service=https://b.org",
    "htc-fleet://connect?service=https://a.org&yes=1", "htc-fleet://connect/now?service=https://a.org",
    "htc-fleet://connect?service=https://a.org#x",
] {
    check(connectLink(link(s)) == .failure(.notAConnectLink), "\(s): \(connectLink(link(s)))")
}

// What the administrator approves.
let command = AdminCommand(service: "https://fleet.example.org", uid: 501)
check(command.shell == "'/opt/htc-zygote/htc-zygote' 'connect' '-service' 'https://fleet.example.org' '-for' '501'", command.shell)
check(command.appleScript.hasPrefix("do shell script \"'/opt/htc-zygote/htc-zygote' 'connect'"), command.appleScript)
check(command.appleScript.hasSuffix("with administrator privileges"), command.appleScript)
check(shellQuote("a'b") == "'a'\\''b'", shellQuote("a'b"))
check(appleScriptString("say \"hi\" \\ there") == "\"say \\\"hi\\\" \\\\ there\"", appleScriptString("say \"hi\" \\ there"))

// A link only fills in the address; nothing runs before the click.
var flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
check(flow.step == .confirm(service: "https://fleet.example.org"), "after a link: \(flow.step)")
flow.update(Glance(connected: true))
check(flow.step == .confirm(service: "https://fleet.example.org"), "a status does not confirm: \(flow.step)")
flow.authorized(.ran)
check(flow.step == .confirm(service: "https://fleet.example.org"), "nothing ran yet: \(flow.step)")
// What is typed does not replace the link's address.
let approved = flow.confirm(address: "https://elsewhere.example.org", uid: 501)
check(approved == AdminCommand(service: "https://fleet.example.org", uid: 501), "\(String(describing: approved))")
check(flow.step == .authorizing(service: "https://fleet.example.org"), "\(flow.step)")
check(flow.confirm(address: "https://fleet.example.org", uid: 501) == nil, "confirmed twice")
flow.authorized(.cancelled)
check(flow.step == .confirm(service: "https://fleet.example.org"), "cancelled: \(flow.step)")
_ = flow.confirm(address: "", uid: 501)
flow.authorized(.ran)
check(flow.step == .following(service: "https://fleet.example.org"), "\(flow.step)")
flow.update(Glance(service: "https://fleet.example.org", connecting: Connecting(code: "BCDF-GHJK", link: "https://fleet.example.org/authorize")))
check(flow.step == .following(service: "https://fleet.example.org") && flow.connecting?.code == "BCDF-GHJK", "\(flow)")
flow.update(Glance(service: "https://fleet.example.org", connected: true, state: Glance.lending))
check(flow.step == .connected(service: "https://fleet.example.org"), "\(flow.step)")

// A refusal ends it.
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
_ = flow.confirm(address: "", uid: 501)
flow.authorized(.ran)
flow.update(Glance(connecting: Connecting(failed: "Staff turned this machine down.")))
check(flow.step == .failed("Staff turned this machine down."), "\(flow.step)")

// From the menu, the address is typed, and must be https.
flow = ConnectFlow()
flow.open(glance: nil)
check(flow.step == .confirm(service: nil), "\(flow.step)")
check(flow.confirm(address: "http://fleet.example.org", uid: 501) == nil && flow.step == .confirm(service: nil), "http: \(flow.step)")
check(flow.confirm(address: " https://fleet.example.org/ ", uid: 501) == AdminCommand(service: "https://fleet.example.org", uid: 501), "typed")

// A Mac that is connected stays with its fleet.
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://other.example.org"),
          glance: Glance(service: "https://fleet.example.org", connected: true, state: Glance.lending))
if case .failed(let text) = flow.step { check(text.contains("fleet.example.org"), text) } else { check(false, "\(flow.step)") }
check(flow.confirm(address: "https://other.example.org", uid: 501) == nil, "confirmed while connected elsewhere")
var idle = ConnectFlow()
check(idle.confirm(address: "https://fleet.example.org", uid: 501) == nil && idle.step == .idle, "confirmed without being asked")
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"),
          glance: Glance(service: "https://fleet.example.org", connected: true, state: Glance.lending))
check(flow.step == .connected(service: "https://fleet.example.org"), "\(flow.step)")
flow.open(link: link("htc-fleet://connect?service=http://fleet.example.org"), glance: nil)
if case .failed = flow.step {} else { check(false, "http link: \(flow.step)") }

// The administrator's dialog, as osascript runs it and says how it ended.
check(command.osascriptArguments == ["-e", command.appleScript], "\(command.osascriptArguments)")
check(osascriptProgram == "/usr/bin/osascript", osascriptProgram)
check(adminResult(status: 0, stderr: "") == .ran, "ran")
check(adminResult(status: 1, stderr: "0:204: execution error: User canceled. (-128)\n") == .cancelled, "cancelled")
let failedText = "0:204: execution error: htc-zygote: cannot reach https://typo.example.org: no such host; nothing on this machine was changed (1)\n"
check(adminResult(status: 1, stderr: failedText) ==
      .failed("Cannot reach https://typo.example.org: no such host; nothing on this machine was changed."), "\(adminResult(status: 1, stderr: failedText))")
check(adminResult(status: 15, stderr: "") == .failed("Connecting did not work."), "\(adminResult(status: 15, stderr: ""))")

// A second link while the person is asked about a fleet is left aside.
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
flow.open(link: link("htc-fleet://connect?service=https://other.example.org"), glance: nil)
check(flow.step == .confirm(service: "https://fleet.example.org") && flow.ignored == "https://other.example.org", "\(flow)")
flow.open(link: link("htc-fleet://connect?service=http://bad.example.org"), glance: nil)
check(flow.step == .confirm(service: "https://fleet.example.org"), "a bad link replaced the question: \(flow.step)")
check(flow.confirm(address: "", uid: 501) == AdminCommand(service: "https://fleet.example.org", uid: 501), "confirmed the other")
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org/"), glance: nil)
check(flow.step == .confirm(service: "https://fleet.example.org") && flow.ignored == nil, "\(flow)")
// One that asks for an address takes the link's.
flow = ConnectFlow()
flow.open(glance: nil)
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
check(flow.step == .confirm(service: "https://fleet.example.org") && flow.ignored == nil, "\(flow)")

// Following ends when the agent no longer connects.
func following(_ connecting: Connecting? = Connecting(code: "BCDF-GHJK")) -> ConnectFlow {
    var f = ConnectFlow()
    f.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
    _ = f.confirm(address: "", uid: 501)
    f.authorized(.ran)
    f.update(Glance(service: "https://fleet.example.org", state: connecting?.acceptedBy == nil ? Glance.notConnected : Glance.waiting,
                    connecting: connecting))
    return f
}
flow = following()
check(flow.step == .following(service: "https://fleet.example.org"), "\(flow.step)")
// The agent started again, and has forgotten it.
flow.update(Glance(service: "https://fleet.example.org", reason: "This machine is not connected to a fleet."))
check(flow.step == .failed("Connecting stopped before this Mac was connected."), "\(flow.step)")
// Staff's wait ended after the enrollment had.
flow = following(Connecting(acceptedBy: "olive"))
check(flow.step == .following(service: "https://fleet.example.org"), "\(flow.step)")
flow.update(Glance(service: "https://fleet.example.org", state: Glance.waiting, connecting: Connecting(acceptedBy: "olive")))
check(flow.step == .following(service: "https://fleet.example.org") && flow.waitingForStaff, "\(flow)")
flow.update(Glance(service: "https://fleet.example.org", reason: "Staff did not approve this machine in time.", connecting: Connecting(acceptedBy: "olive")))
check(flow.step == .failed("Staff did not approve this machine in time."), "\(flow.step)")
// The agent started again while the Mac waited for staff.
flow = following(nil)
check(flow.step == .failed("Connecting stopped before this Mac was connected."), "nothing to follow: \(flow.step)")
flow = following(Connecting(acceptedBy: "olive"))
flow.update(Glance(service: "https://fleet.example.org", state: Glance.waiting, reason: "Waiting for staff to approve this machine."))
check(flow.step == .following(service: "https://fleet.example.org") && flow.waitingForStaff, "\(flow)")
flow.update(Glance(service: "https://fleet.example.org", reason: "Staff turned this machine down."))
check(flow.step == .failed("Staff turned this machine down."), "\(flow.step)")

// Opened again, the window follows what goes on.
flow = ConnectFlow()
flow.open(glance: Glance(service: "https://fleet.example.org", connecting: Connecting(code: "BCDF-GHJK")))
check(flow.step == .following(service: "https://fleet.example.org") && flow.connecting?.code == "BCDF-GHJK", "\(flow)")
flow = ConnectFlow()
flow.open(glance: Glance(service: "https://fleet.example.org", state: Glance.waiting))
check(flow.step == .following(service: "https://fleet.example.org") && flow.waitingForStaff, "\(flow)")
for over in [Connecting(code: "BCDF-GHJK", failed: "Stopped."), Connecting(acceptedBy: "olive"), Connecting(done: true)] {
    flow = ConnectFlow()
    flow.open(glance: Glance(service: "https://fleet.example.org", connecting: over))
    check(flow.step == .confirm(service: "https://fleet.example.org"), "\(over): \(flow.step)")
}
flow = following()
flow.startOver(glance: Glance(service: "https://fleet.example.org", connecting: Connecting(code: "BCDF-GHJK")))
check(flow.step == .confirm(service: "https://fleet.example.org"), "start over: \(flow.step)")

// The switch that the menu offers.
check(Glance(connected: true, state: Glance.lending).offeredSwitch == .pause, "lending")
check(Glance(connected: true, state: Glance.paused, pausedBy: Glance.pausedByYou).offeredSwitch == .resume, "paused by you")
check(Glance(connected: true, state: Glance.paused, pausedBy: Glance.pausedByOther).offeredSwitch == .resume, "paused by another")
check(Glance(connected: true, state: Glance.paused, pausedBy: Glance.pausedByAdministrator).offeredSwitch == .none, "paused by root")
check(Glance(connected: true, state: Glance.paused).offeredSwitch == .pause, "paused by the policy")
check(Glance(connected: false).offeredSwitch == .none, "not connected")
check((try? Glance.decode(Data("{\"connected\":true,\"state\":\"paused\",\"reason\":\"Paused by an administrator.\",\"paused_by\":\"administrator\"}".utf8)))?.pausedBy == "administrator", "paused_by")

// An administrator's approval may have started an enrollment before Cancel:
// the window follows it.
let codeGoesOn = Glance(service: "https://fleet.example.org", connecting: Connecting(code: "BCDF-GHJK"))
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
_ = flow.confirm(address: "", uid: 501)
flow.authorized(.cancelled, glance: codeGoesOn)
check(flow.step == .following(service: "https://fleet.example.org") && flow.connecting?.code == "BCDF-GHJK", "cancelled after approval: \(flow)")
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org"), glance: nil)
_ = flow.confirm(address: "", uid: 501)
flow.authorized(.cancelled, glance: Glance(service: "https://fleet.example.org"))
check(flow.step == .confirm(service: "https://fleet.example.org"), "cancelled: \(flow.step)")
flow.reopen(glance: Glance(service: "https://fleet.example.org"))
check(flow.step == .confirm(service: "https://fleet.example.org"), "reopened without an enrollment: \(flow.step)")
flow.reopen(glance: codeGoesOn)
check(flow.step == .following(service: "https://fleet.example.org"), "reopened: \(flow.step)")
flow = ConnectFlow()
flow.reopen(glance: codeGoesOn)
check(flow.step == .idle, "reopen asks nothing: \(flow.step)")

// A Mac between two services of its settings offers no Connect, and says why.
let between = Glance(service: "https://new.example.org", reason: "Checking that the fleet knows this machine.",
                     enrolledElsewhere: "https://old.example.org")
check(!between.offersConnect, "offers Connect between services")
check(Glance().offersConnect && !Glance(connected: true).offersConnect && !Glance(state: Glance.waiting).offersConnect, "offersConnect")
flow = ConnectFlow()
flow.open(glance: between)
if case .failed(let text) = flow.step {
    check(text.contains("old.example.org") && text.contains("new.example.org"), text)
} else {
    check(false, "between: \(flow.step)")
}
check((try? Glance.decode(Data("{\"connected\":false,\"state\":\"not-connected\",\"reason\":\"\",\"enrolled_elsewhere\":\"https://a.org\"}".utf8)))?.enrolledElsewhere == "https://a.org", "enrolled_elsewhere")

// A link while the Mac waits for staff does not ask: it follows the wait for
// that fleet, and says that the Mac waits for another.
let waits = Glance(service: "https://fleet.example.org", state: Glance.waiting, reason: "Waiting for staff to approve this machine.",
                   waitsAt: "https://fleet.example.org")
check(!waits.offersConnect && waits.waitingFleet == "https://fleet.example.org", "waits: \(waits)")
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://other.example.org"), glance: waits)
check(flow.step == .failed("This Mac waits for approval at fleet.example.org. To connect it to another fleet, try again once staff there have answered."),
      "link to another fleet while waiting: \(flow.step)")
flow.startOver(glance: waits)
check(flow.step == .following(service: "https://fleet.example.org") && flow.waitingForStaff, "start over while waiting: \(flow)")
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://fleet.example.org/"), glance: waits)
check(flow.step == .following(service: "https://fleet.example.org") && flow.waitingForStaff, "link to the same fleet while waiting: \(flow)")
// The settings moved to another fleet while the Mac waits for the first.
let waitsBefore = Glance(service: "https://new.example.org", state: Glance.waiting, waitsAt: "https://old.example.org")
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://new.example.org"), glance: waitsBefore)
if case .failed(let text) = flow.step {
    check(text.contains("approval at old.example.org"), text)
} else {
    check(false, "waits for the fleet before: \(flow.step)")
}
flow = ConnectFlow()
flow.open(glance: waitsBefore)
check(flow.step == .following(service: "https://old.example.org"), "menu while waiting for the fleet before: \(flow.step)")
// A Mac whose agent does not say where it waits, waits for its service.
flow = ConnectFlow()
flow.open(link: link("htc-fleet://connect?service=https://other.example.org"), glance: Glance(service: "https://fleet.example.org", state: Glance.waiting))
check(flow.step == .failed("This Mac waits for approval at fleet.example.org. To connect it to another fleet, try again once staff there have answered."),
      "without waits_at: \(flow.step)")
check((try? Glance.decode(Data("{\"connected\":false,\"state\":\"waiting\",\"reason\":\"\",\"waits_at\":\"https://a.org\"}".utf8)))?.waitingFleet == "https://a.org", "waits_at")

// What the agent says.
let json = """
{"service":"https://fleet.example.org","connected":false,"state":"not-connected","reason":"This machine is not connected to a fleet.",
 "connecting":{"code":"BCDF-GHJK","link":"https://fleet.example.org/authorize?user_code=BCDF-GHJK","expires":"2026-12-21T17:15:04.123456-06:00"}}
"""
if let g = try? Glance.decode(Data(json.utf8)) {
    check(g.title == "Not connected" && g.connecting?.code == "BCDF-GHJK" && g.connecting?.expiry != nil, "\(g)")
} else {
    check(false, "cannot decode \(json)")
}
check((try? Glance.decode(Data("{\"connected\":true,\"state\":\"lending\",\"reason\":\"Ready for jobs.\",\"machine_page\":\"https://f/machines/h-1\"}".utf8)))?.machinePage == "https://f/machines/h-1", "machine page")
check(browsable("https://fleet.example.org/machines/h-1") != nil && browsable("http://fleet.example.org") == nil && browsable("file:///etc") == nil, "browsable")

// HTTP answers.
if let (status, body) = parseResponse(Data("HTTP/1.0 403 Forbidden\r\nContent-Type: text/plain\r\n\r\nonly the person\n".utf8)) {
    check(status == 403 && String(decoding: body, as: UTF8.self) == "only the person\n", "\(status)")
} else {
    check(false, "403 not read")
}
check(parseResponse(Data("HTTP/1.1 204 No Content\r\n\r\n".utf8))?.0 == 204, "204")
check(parseResponse(Data("garbage".utf8)) == nil, "garbage")
check(adminFailure("htc-zygote: this machine is connected to https://a.org; remove it there first\n") ==
      "This machine is connected to https://a.org; remove it there first.", adminFailure("htc-zygote: x"))

// The client against a socket that is not there.
do {
    _ = try AgentClient(path: "/private/var/run/htc-zygote/nothing-here.sock").glance()
    check(false, "answered")
} catch let e as AgentError {
    check(e == .notRunning, "\(e)")
} catch {
    check(false, "\(error)")
}

if failures > 0 {
    print("\(failures) failed")
    exit(1)
}
print("ok")
