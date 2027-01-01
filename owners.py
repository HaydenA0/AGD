# Runs in LLDB after graph.py, see owners.go.
def agd_locals(target, thread, options):
    """Returns [name, line of the declaration, address] of the variables in
    each of the frames, in the order that the adapter shows them in."""
    result = []
    for index in options["frames"]:
        variables = []
        for v in thread.GetFrameAtIndex(index).GetVariables(True, True, False, True):
            address = v.GetLoadAddress()
            known = address != lldb.LLDB_INVALID_ADDRESS
            variables.append([v.GetName() or "", v.GetDeclaration().GetLine(), address if known else 0])
        result.append(variables)
    return {"calls": result}
