"""Runs the plane package's reconcile.py over an in-memory stand-in for the few
Plane models and Django calls it uses, and prints the workspaces it left.

    fake_plane.py <reconcile.py> <state.json>

Plane itself is an image of several hundred MB with a database behind it; this
keeps the membership rules testable in `make test`. Anything the script calls
that is not here fails the run, so the stand-in cannot drift silently.
"""
import contextlib, io, itertools, json, sys, types, urllib.error, urllib.request

ids = itertools.count(1)


class Row:
    defaults = {}

    def __init__(self, **kw):
        self.pk = self.id = next(ids)
        for k, v in {**self.defaults, **kw}.items():
            setattr(self, k, v)

    def __setattr__(self, k, v):
        # Django keeps `owner` and `owner_id` together.
        object.__setattr__(self, k, v)
        if isinstance(v, Row):
            object.__setattr__(self, k + "_id", v.pk)
        elif k.endswith("_id") and k[:-3] in self.relations:
            object.__setattr__(self, k[:-3], next(u for u in self.relations[k[:-3]].rows if u.pk == v))

    relations = {}

    def refresh_from_db(self):
        pass


class Query(list):
    def filter(self, **kw):
        return Query(r for r in self if all(self.match(r, k, v) for k, v in kw.items()))

    def exclude(self, **kw):
        return Query(r for r in self if not all(self.match(r, k, v) for k, v in kw.items()))

    @staticmethod
    def match(row, key, want):
        *path, op = key.split("__")
        if op not in ("in", "gt", "isnull"):
            path, op = path + [op], "eq"
        for p in path:
            row = getattr(row, p)
        return {"eq": lambda: row == want, "in": lambda: row in list(want), "gt": lambda: row > want,
                "isnull": lambda: (row is None) == want}[op]()

    def first(self):
        return self[0] if self else None

    def select_related(self, *_):
        return self

    def order_by(self, *_):
        return self

    def values(self, *_):
        return self

    def annotate(self, **kw):
        for name, fn in kw.items():
            for r in self:
                setattr(r, name, fn(r))
        return self

    def values_list(self, *names, flat=False):
        return Query(getattr(r, names[0]) if flat else tuple(getattr(r, n) for n in names) for r in self)

    def update(self, **kw):
        for r in self:
            for k, v in kw.items():
                setattr(r, k, v)
        return len(self)


def model(kind, relations=None, **defaults):
    cls = type(kind, (Row,), {"rows": [], "defaults": defaults, "relations": relations or {}})

    class Manager:
        def __getattr__(self, attr):
            return getattr(Query(cls.rows), attr)

        def create(self, **kw):
            cls.rows.append(cls(**kw))
            return cls.rows[-1]

        def get_or_create(self, **kw):
            return self.filter(**kw).first() or self.create(**kw), None

        def bulk_create(self, rows, batch_size=None, ignore_conflicts=False):
            cls.rows.extend(rows)

        def bulk_update(self, rows, fields, batch_size=None):
            assert all(r in cls.rows for r in rows)

    cls.objects = cls.all_objects = Manager()
    return cls


User = model("User", is_active=True, is_bot=False, last_logout_time=None, last_login_medium="email")
User.get_display_name = staticmethod(lambda mail: mail.split("@")[0])
Profile = model("Profile")
Workspace = model("Workspace", {"owner": User}, name="")
APIToken = model("APIToken", {"user": User}, is_active=True, workspace=None, created_at=0)
WorkspaceMember = model("WorkspaceMember", {"member": User}, is_active=True)
Project = model("Project", {"workspace": Workspace}, external_source=None, external_id=None, deleted=False)
ProjectMember = model("ProjectMember", {"member": User, "project": Project, "workspace": Workspace}, is_active=True)
ProjectUserProperty = model("ProjectUserProperty", {"user": User, "project": Project, "workspace": Workspace})
ProjectIdentifier = model("ProjectIdentifier", {"workspace": Workspace})


class LiveProjects:
    """Plane's default manager hides what was deleted; all_objects does not."""
    def __getattr__(self, attr):
        return getattr(Query(p for p in Project.rows if not p.deleted), attr)


Project.objects = LiveProjects()
Project.objects_create = Project.all_objects.create

real_urlopen = urllib.request.urlopen


def urlopen(req, **kw):
    """Plane's create-project endpoint, with the refusals the real one has."""
    if not isinstance(req, urllib.request.Request) or req.get_method() != "POST":
        return real_urlopen(req, **kw)
    body, slug = json.loads(req.data), req.full_url.split("/workspaces/")[1].split("/")[0]
    if body["external_id"] in (state.get("raced") or []):  # the console got there first
        state["raced"].remove(body["external_id"])
        Project.objects_create(workspace=next(w for w in Workspace.rows if w.slug == slug), **body)
    live = [p for p in Project.rows if p.workspace.slug == slug and not p.deleted]
    refused = (403 if req.get_header("X-api-key") != "console-key" else
               400 if set(body["name"]) & set("&+,:;$^}{*=?@#|'<>.()%!-") or len(body["identifier"]) > 12 else
               409 if any(body["name"] == p.name or body["identifier"] == p.identifier for p in live) else None)
    if refused:
        raise urllib.error.HTTPError(req.full_url, refused, "refused", {}, io.BytesIO(b"refused"))
    ws = next(w for w in Workspace.rows if w.slug == slug)
    Project.objects_create(workspace=ws, **body)
    return contextlib.nullcontext()


urllib.request.urlopen = urlopen

modules = {
    "django.contrib.auth.hashers": {"make_password": lambda _: "!"},
    "django.db": {"transaction": types.SimpleNamespace(atomic=contextlib.nullcontext)},
    "django.db.models": {"Min": lambda f: lambda r: getattr(r, f)},
    "django.db.models.functions": {"Lower": lambda f: lambda r: getattr(r, f).lower()},
    "plane.db.models": {c.__name__: c for c in (User, Profile, Workspace, APIToken, WorkspaceMember, Project,
                                               ProjectIdentifier, ProjectMember, ProjectUserProperty)},
    "plane.utils.cache": {"invalidate_cache_directly": lambda **_: None},
}
for path, names in modules.items():
    parts = path.split(".")
    for i in range(1, len(parts) + 1):
        sys.modules.setdefault(".".join(parts[:i]), types.ModuleType(".".join(parts[:i])))
    vars(sys.modules[path]).update(names)

script, state = open(sys.argv[1]).read(), json.load(open(sys.argv[2]))


def user(mail):
    medium = "email" if mail in (state["local"] or []) else "keycloak"
    return User.objects.filter(email=mail).first() or User.objects.create(email=mail, last_login_medium=medium)


for slug, w in state["workspaces"].items():
    ws = Workspace.objects.create(slug=slug, owner=user(w["owner"]))
    for mail, role in w["members"].items():
        WorkspaceMember.objects.create(workspace=ws, member=user(mail), role=role)
    for p in w.get("projects") or []:
        row = Project.objects_create(workspace=ws, **{k: v for k, v in p.items() if k != "members"})
        for mail, role in (p.get("members") or {}).items():
            ProjectMember.objects.create(project=row, workspace=ws, member=user(mail), role=abs(role), is_active=role > 0)
APIToken.objects.create(user=user(state["workspaces"]["adhar"]["owner"]), label="adhar-console", token="console-key")

log, failed = io.StringIO(), ""
with contextlib.redirect_stdout(log):
    try:
        exec(script, {"__name__": "__main__"})
    except SystemExit as e:
        failed = str(e.code or "")
json.dump({"failed": failed, "log": log.getvalue(), "workspaces": {
    w.slug: {"owner": w.owner.email, "name": w.name,
             "members": {m.member.email: m.role for m in WorkspaceMember.rows if m.workspace is w and m.is_active},
             "projects": [{"name": p.name, "identifier": p.identifier, "external_id": p.external_id, "deleted": p.deleted,
                           "intake_view": bool(getattr(p, "intake_view", False)),
                           "members": {m.member.email: m.role for m in ProjectMember.rows if m.project is p and m.is_active}}
                          for p in Project.rows if p.workspace is w] or None}
    for w in Workspace.rows}}, sys.stdout)
