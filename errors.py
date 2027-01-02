# Runs in LLDB, see errorpath.go. In a program without optimizations, the
# question mark operator calls from_residual when there is an error, and nothing
# when there is none.
import json, os, re

agd_errors = {"count": 0, "stopped": False}

def agd_watch_errors(folder, output, most):
    target = lldb.debugger.GetSelectedTarget()
    agd_errors.update(folder=os.path.realpath(folder) + "/", output=output, most=most)
    b = target.BreakpointCreateByRegex("from_residual")
    b.SetScriptCallbackFunction("agd_on_error")
    agd_errors["breakpoint"] = b.GetID()

def agd_place(frame):
    """Returns the function, path and line of a frame, or None outside the folder."""
    entry = frame.GetLineEntry()
    path = entry.GetFileSpec().fullpath
    if not path or not os.path.realpath(path).startswith(agd_errors["folder"]):
        return None
    return [frame.GetFunctionName() or "", os.path.realpath(path)[len(agd_errors["folder"]):], entry.GetLine()]

def agd_passes_on(target, frame):
    """Tells whether the function returns the error that the call it is in
    returns: the result goes to another question mark, or is returned as it is."""
    at = frame.GetPCAddress()
    for _ in range(4):
        for i in target.ReadInstructions(at, 80):
            name = i.GetMnemonic(target)
            if name.startswith("ret"):
                return True
            if not name.startswith(("call", "j")):
                continue
            match = re.search(r"0x[0-9a-f]+", i.GetOperands(target))
            if not match or "[" in i.GetOperands(target):
                return False
            to = target.ResolveLoadAddress(int(match.group(0), 16))
            if name.startswith("jmp"):
                at = to
                break
            if name.startswith("j"):
                return False  # a match, or something like it
            called = to.GetSymbol().GetName() or ""
            if "Try" in called and called.endswith("branch"):
                return True
            if "drop_in_place" in called and "Result" not in called:
                continue
            if not re.search(r"(Result.*::(map_err|inspect_err)|[cC]ontext)", called):
                return False
        else:
            return False
    return False

def agd_ends_program(target, frames):
    for i, frame in enumerate(frames):
        name = frame.GetFunctionName() or ""
        if i + 1 == len(frames) or agd_place(frame) is None:
            return False
        if re.search(r"(^|::)main$", name) and agd_place(frames[i + 1]) is None:
            return True
        if not agd_passes_on(target, frames[i + 1]):
            return False
    return False

def agd_error_text(target, frame):
    value = frame.FindVariable("residual")
    kind = value.GetType().GetName() or ""
    kind = kind.split("Infallible, ", 1)[-1][:-1]
    if kind != "std::io::error::Error":
        return kind
    process, problem = target.GetProcess(), lldb.SBError()
    word = process.ReadPointerFromMemory(value.GetLoadAddress(), problem)
    if problem.Fail():
        return kind
    def name_of(number):
        for member in target.FindFirstType("std::io::error::ErrorKind").GetEnumMembers():
            if member.GetValueAsUnsigned() == number:
                return member.GetName()
        return "std::io::Error"
    # The lowest two bits tell what the word is, see std::io::error::repr_bitpacked.
    tag = word & 3
    if tag == 0:  # a constant: the message and then the kind
        start = process.ReadPointerFromMemory(word, problem)
        length = process.ReadPointerFromMemory(word + 8, problem)
        number = process.ReadUnsignedFromMemory(word + 16, 1, problem)
        if problem.Fail() or not 0 < length < 200:
            return kind
        text = process.ReadMemory(start, length, problem)
        return kind if problem.Fail() else "%s: %s" % (name_of(number), text.decode("utf-8", "replace"))
    if tag == 1:  # an error of its own in a box: two pointers and then the kind
        number = process.ReadUnsignedFromMemory(word - 1 + 16, 1, problem)
        return kind if problem.Fail() else name_of(number)
    if tag == 2:
        return os.strerror(word >> 32)
    return name_of(word >> 32)

def agd_on_error(frame, location, unused):
    try:
        return agd_record_error(frame)
    except Exception as e:
        print("agd:", e)
        return False

def agd_record_error(frame):
    thread = frame.GetThread()
    target = thread.GetProcess().GetTarget()
    if "option::Option" in (frame.GetSymbol().GetName() or ""):
        return False
    agd_errors["count"] += 1
    if agd_errors["count"] > agd_errors["most"]:  # they would slow the program down too much
        target.FindBreakpointByID(agd_errors["breakpoint"]).SetEnabled(False)
        return False
    if thread.GetThreadID() != thread.GetProcess().GetProcessID():
        return False  # only the main thread's errors can reach the end of main
    frames = [thread.GetFrameAtIndex(i) for i in range(1, min(thread.GetNumFrames(), 100))]
    places = [p for p in map(agd_place, frames) if p]
    if not places:
        return False
    stops = not agd_errors["stopped"] and agd_ends_program(target, frames)
    agd_errors["stopped"] = agd_errors["stopped"] or stops
    with open(agd_errors["output"], "a") as f:
        f.write(json.dumps({"text": agd_error_text(target, frame), "places": places, "stops": stops}) + "\n")
    return stops
