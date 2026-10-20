//go:build race

package main

// raceBuild — тесты собраны с -race: бинарь для векторов стенда собирается так
// же, чтобы взять зависимости из кэша сборки тестов, а не компилировать их
// второй раз (vectors_test.go, buildBinary).
const raceBuild = true
