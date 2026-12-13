//go:build compat

package compat

import (
	"os"
	"path/filepath"
	"testing"
)

// moreRuntimeSources are sources Google's builder builds with the Java,
// Ruby, PHP and .NET runtimes alone: no dependency to download (no Maven
// or Gradle build, no gem, no Composer package, no NuGet package), so the
// build needs nothing past the runtimes it installs (#2759).
var moreRuntimeSources = map[string]map[string][]byte{
	"ruby": {
		"Gemfile":      []byte("source \"https://rubygems.org\"\n"),
		"Gemfile.lock": []byte("GEM\n  remote: https://rubygems.org/\n  specs:\n\nPLATFORMS\n  ruby\n\nDEPENDENCIES\n"),
		"Procfile":     []byte("web: ruby app.rb\n"),
		"app.rb": []byte(`require "socket"

server = TCPServer.new("0.0.0.0", Integer(ENV.fetch("PORT", "8080")))
loop do
  client = server.accept
  while (line = client.gets) && line != "\r\n"; end
  body = "built with ruby"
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
// JAR, run on Canonical's JDK 21), a Ruby 3.4, a PHP 8.4 and a .NET 8
// source with buildpack_build through SubmitBuild, and a PHP function
// (function_target) with Google's PHP functions builder, on its
// google-gae-22 stack. Google's builders install each runtime during the
// build: under `up --offline` from the offline cache (prefetch's
// buildpacks group), through the build's own registry (#2759). Where the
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
	// Google's PHP functions builder (its own image, on google-gae-22),
	// which an offline build gives the same runtime settings.
	t.Run("php-function", func(t *testing.T) {
		fn := map[string][]byte{
			"index.php": []byte("<?php\nuse Psr\\Http\\Message\\ServerRequestInterface;\n\nfunction hello(ServerRequestInterface $request): string\n{\n    return 'built with php-function';\n}\n"),
		}
		buildRuntimeSource(t, h.For(t), bc, rc, "php-function", fn, "hello", "built with php-function")
	})
}
