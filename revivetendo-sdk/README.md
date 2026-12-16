# Revivetendo

Build 3DS homebrew that ships through revivetendo.nicochristmann.net's eShop, without
touching makerom/smdhtool/bannertool yourself.

## Layout

```
source/                   your C/C++ sources
revivetendo-app-meta.xml  cosmetic metadata + build options (see comments inside)
Makefile                  canonical build file - do not edit, it's overwritten on every build
app.mk.example            copy to app.mk to add your own LIBS/INCLUDES/SOURCES
```

## Workflow

1. Push this layout to a git repo (public or a URL your account can read).
2. On your app's page at revivetendo.nicochristmann.net ("My Apps"), set the git URL and
   click **Sync source**.
3. Click **Build (dev)** to get a raw `.cia` you can sideload and test
   immediately - these never touch the eShop.
4. When it's ready, click **Build (release)**. Your first release goes
   into the Apps channel pending staff review (unless you're already a
   verified developer with another live app, in which case it goes live
   right away); every release after that ships as an update to players
   who already have it installed.

## Title id / identity

Your app's title id, product code and category are assigned automatically
and can't be set from your source tree - this keeps every submission's
identity consistent with what's configured on your app's page. Only
`revivetendo-app-meta.xml`'s cosmetic fields (HOME Menu banner name/
description/icon/banner/chime, save data size, extra services) are yours
to control.

## Extra services

List any beyond the baseline (filesystem, graphics, input) your app needs
in `revivetendo-app-meta.xml`'s `<services>` block - see the comments in
that file for the supported list. An unrecognized service is dropped with
a warning rather than guessed at.
