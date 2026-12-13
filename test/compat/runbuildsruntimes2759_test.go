//go:build compat

package compat

import (
	"os"
	"path/filepath"
	"testing"
)

// moreRuntimeSources are sources Google's builder builds with the Java,
// Ruby, PHP and .NET runtimes (#2759): no Maven or Gradle build, no
// Composer package and no NuGet package. The Ruby app has a Gemfile and
// lockfile (Rack, Bundler 2.6.9), so the builder installs RubyGems 3.3.15
// and the gems from rubygems.org: under `up --offline`, from the build's
// download mirror (#2776).
var moreRuntimeSources = map[string]map[string][]byte{
	"ruby": {
		"Procfile": []byte("web: ruby app.rb\n"),
		"Gemfile":  []byte("source \"https://rubygems.org\"\n\ngem \"rack\", \"3.2.8\"\n"),
		"Gemfile.lock": []byte(`GEM
  remote: https://rubygems.org/
  specs:
    rack (3.2.8)

PLATFORMS
  ruby
  x86_64-linux

DEPENDENCIES
  rack (= 3.2.8)

BUNDLED WITH
   2.6.9
`),
		"app.rb": []byte(`require "bundler/setup"
require "rack"
require "socket"

server = TCPServer.new("0.0.0.0", Integer(ENV.fetch("PORT", "8080")))
loop do
  client = server.accept
  while (line = client.gets) && line != "\r\n"; end
  body = "built with ruby, rack #{Rack.release}"
  client.print "HTTP/1.1 200 OK\r\nContent-Length: #{body.bytesize}\r\nConnection: close\r\n\r\n#{body}"
  client.close
end
`),
	},
	"php": {
		"index.php": []byte("<?php\necho 'built with php';\n"),
	},
	"dotnet": {
		"Hello.csproj": []byte(`<Project Sdk="Microsoft.NET.Sdk.Web">
  <PropertyGroup>
    <TargetFramework>net8.0</TargetFramework>
    <ImplicitUsings>enable</ImplicitUsings>
  </PropertyGroup>
</Project>
`),
		"Program.cs": []byte(`var app = WebApplication.Create(args);
app.MapGet("/", () => "built with dotnet");
app.Run("http://0.0.0.0:" + (Environment.GetEnvironmentVariable("PORT") ?? "8080"));
`),
	},
}

// covers: google.cloud.run.v2.Builds/SubmitBuild
//
// TestFunctionsSubmitBuildRuntimesMore2759 builds a Java (an executable
// JAR, run on Canonical's JDK 21), a Ruby 3.4 (with a Gemfile.lock,
// #2776), a PHP 8.4 and a .NET 8 source with buildpack_build through
// SubmitBuild. Google's builder installs each runtime during the build:
// under `up --offline` from the offline cache (prefetch's buildpacks
// group), through the build's own registry (#2759), and RubyGems and the
// gems from the build's download mirror. Where the
// nodes run the builder's platform it deploys each image and reads its
// answer. Gated with the other source builds (functions.yml).
func TestFunctionsSubmitBuildRuntimesMore2759(t *testing.T) {
	requireBuildTools(t)
	h := New(t)
	bc := buildsClient(t, h)
	rc := runClient(t, h)
	removeNewPackVolumes(t)
	jar, err := os.ReadFile(filepath.Join(moduleRoot(t), "testdata", "runtime-java", "hello.jar"))
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]map[string][]byte{"java": {"hello.jar": jar}}
	for lang, files := range moreRuntimeSources {
		sources[lang] = files
	}
	for _, lang := range []string{"java", "ruby", "php", "dotnet"} {
		t.Run(lang, func(t *testing.T) {
			buildRuntimeSource(t, h.For(t), bc, rc, lang, sources[lang], "", "built with "+lang)
		})
	}
}

// covers: google.cloud.run.v2.Builds/SubmitBuild
//
// TestFunctionsSubmitBuildPHPFunction2775 builds a PHP function with no
// composer.json through SubmitBuild's buildpack_build with a
// function_target, which picks Google's PHP functions builder: it installs
// Composer 2.2.24 from getcomposer.org (its installer checked against
// composer.github.io/installer.sig) and `composer install`s the Functions
// Framework's lockfile from GitHub. Under `up --offline` those come from
// the build's download mirror (#2775). Where the nodes run the builder's
// platform it deploys the image and reads its answer. Gated with the
// other source builds (functions.yml).
func TestFunctionsSubmitBuildPHPFunction2775(t *testing.T) {
	requireBuildTools(t)
	h := New(t)
	bc := buildsClient(t, h)
	rc := runClient(t, h)
	removeNewPackVolumes(t)
	buildRuntimeSource(t, h, bc, rc, "php-function", map[string][]byte{"index.php": []byte(`<?php
use Psr\Http\Message\ServerRequestInterface;

function hello(ServerRequestInterface $request): string
{
    return 'built with php-function';
}
`)}, "hello", "built with php-function")
}
