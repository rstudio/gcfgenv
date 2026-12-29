# gcfgenv

[![Go Reference](https://pkg.go.dev/badge/github.com/rstudio/gcfgenv.svg)](https://pkg.go.dev/github.com/rstudio/gcfgenv)

`gcfgenv` is a Go package for configuring applications with environment
variables in addition to their existing configuration files.

The precise goal is to provide environment variable overrides for [`gcfg`
configurations](https://gopkg.in/gcfg.v1) without the need to specify anything
manually whatsoever. There is a strong "convention over configuration" ethos.

`gcfgenv` is **not** a general-purpose way to read environment variables into a
struct -- the package only supports to structures and conventions permitted by
`gcfg`, which are comparatively limited.

## Usage

There are two exported functions:

* `ReadWithEnvInto()`, which wraps `gcfg.ReadInto()`; and
* `ReadFileWithEnvInto()`, which wraps `gcfg.ReadFileInto()`

Each has a `...Report()` variant, `ReadWithEnvIntoReport()` and
`ReadFileWithEnvIntoReport()`, that also returns a `Report` naming the
environment variables it applied and the ones it did not:

* `Applied` lists every variable that set a field.
* `Unused` lists every variable that carries the prefix followed by a section's
  name and an underscore, such as `APPNAME_SEC_TYPO`, but set nothing. Other
  variables carrying the prefix may belong to something else, so they are left
  out. `Unused` is empty when there is no prefix.
* A section declared as a pointer to a struct is not set from the environment,
  so its variables appear in neither list.

A `Report` holds names only, never values, so it is safe to log.

On a fatal error the `Report` is empty. `gcfg` also returns non-fatal warnings,
such as an unknown variable in the file, and the `Report` is complete alongside
them. `gcfg.FatalOnly(err)` returns nil when the error holds only warnings.

Configuration fields are converted to environment variables using the follow
rules:

* Section and field names (including those using [the `gcfg` struct
  tag](https://pkg.go.dev/gopkg.in/gcfg.v1#hdr-Data_structure)) are converted to
  uppercase.
* Slice fields use `,` as a separator.
* Slice fields are appended to rather than replaced (as with the original `gcfg`
  package).
* Dashes are converted to underscores.
* Subsection names are left as-is.
* Leaving the subsection name out sets the unnamed subsection, written as a
  plain `[sec]` heading in a file. Where a name could be read either way, as
  with properties named `A_B` and `B`, `SEC_A_B` is property `B` of
  subsection `A`.
* Leaving the subsection name out creates the unnamed subsection only when the
  section has no named subsection, from the file or from another variable.
  Otherwise the variable sets nothing and is reported as unused.
  To name the unnamed subsection, omit the subsection name and its separator
  (`SEC_FIELD`, not `SEC__FIELD`). An empty key in the named-subsection pass
  does not create an unnamed subsection.
* When one property's name ends in another's, as with `Other_Field` and
  `Field`, a variable such as `SEC_K_OTHER_FIELD` sets whichever of the two is
  declared first in the struct, with the rest of the name as the subsection.
* Anonymous embedded structs are flattened, as in `gcfg`. A section or field
  declared on an embedded struct is named as though it were declared on the
  outer struct. An exported embedded struct is also addressable by its type
  name when its type implements `encoding.TextUnmarshaler`, as `time.Time`
  does; otherwise the variable is ignored. An unexported one is reachable only
  through its fields.
* Where two names compete, the shallower wins, and otherwise neither is
  reachable, as in Go.
* Only the part of a `gcfg` tag before the first comma names the field. Options
  after it, such as `int=dho`, are honored.

For example, the following environment variables (and global prefix `APPNAME_`):

``` shell
APPNAME_SEC_k1_FIELD=cats
APPNAME_SEC_k1_OTHER_FIELD=zebras,elephants
```

are equivalent to the following configuration file:

``` ini
[sec "k1"]
field = cats
other-field = zebras
other-field = elephants
```

## Limitations

* Slice fields that may legitimately contain `,` in their entries cannot be
  parsed correctly.

* No support for setting `gcfg`'s "default values" subsection. It is not
  possible to determine after the initial configuration file pass whether a
  value was defaulted, so resetting a field's default via environment variable
  could lead to surprising results.

* Modifying subsections with whitespace in the heading (i.e. `[Section "Sub
  Section"]`) requires using environment variables with whitespace, since any
  form of automatic substitution (with e.g. `_` or `-`) would lead to ambiguity.
  However, most shells and other tools do not handle whitespace in environment
  variables well, so we recommend using `snake_case` or `kebab-case` in
  subsection headings instead.

Known cases where an environment variable and a file entry disagree:

* A `big.Int` field infers its base, so `0777` is 511 from an environment
  variable and 777 from a file.

* A `uintptr` field cannot be set, and the attempt fails the read.

* A property or section promoted through an embedded pointer is not reachable.

* An exported embedded struct, or pointer to one, whose type does not
  implement `encoding.TextUnmarshaler` is ignored when named by its type name.
  `gcfg` accepts the name in a file and then fails to parse the value.

* Competing names are resolved on the environment variable name rather than the
  Go field name, so two fields whose Go names collide but whose tags do not are
  settable here and refused by `gcfg`.

* A variable with no subsection name, such as `APPNAME_SEC_FIELD`, is unused
  when the section has a named subsection and no unnamed one. In a file, a
  plain `[sec]` heading creates the unnamed subsection alongside the named
  ones.

* `Default_<Section>` is matched by Go field name, where `gcfg` folds
  `default-<section name>`. A section renamed by a tag takes its defaults from
  one and not the other.

## Versioning

`gcfgenv` follows semantic versioning.

## License

Licensed under the Apache License, Version 2.0. See `LICENSE` for details.
