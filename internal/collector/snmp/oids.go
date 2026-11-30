package snmp

// 常用 OID。参考 RFC 1213（MIB-II）、RFC 2790（HOST-RESOURCES-MIB）、RFC 3805（Printer-MIB v2）。
const (
	OIDSysDescr    = "1.3.6.1.2.1.1.1.0"
	OIDSysObjectID = "1.3.6.1.2.1.1.2.0"
	OIDSysContact  = "1.3.6.1.2.1.1.4.0"
	OIDSysName     = "1.3.6.1.2.1.1.5.0"
	OIDSysLocation = "1.3.6.1.2.1.1.6.0"

	// 以下几个带 .1 的是“打印机在 hrDeviceTable 第 1 行”时的 OID，仅用于测试和兼容；
	// 采集和解析使用下面的 *Col 整列，并通过 hrPrinterTable 找到打印机所在的行。
	OIDHrDeviceDescr            = "1.3.6.1.2.1.25.3.2.1.3.1"
	OIDHrDeviceStatus           = "1.3.6.1.2.1.25.3.2.1.5.1"
	OIDHrPrinterStatus          = "1.3.6.1.2.1.25.3.5.1.1.1"
	OIDHrPrinterDetectedErrorSt = "1.3.6.1.2.1.25.3.5.1.2.1"

	OIDPrtGeneralSerialNumber = "1.3.6.1.2.1.43.5.1.1.17.1"
	OIDPrtMarkerLifeCount     = "1.3.6.1.2.1.43.10.2.1.4.1.1"

	OIDHrDeviceDescrCol      = "1.3.6.1.2.1.25.3.2.1.3"
	OIDHrDeviceStatusCol     = "1.3.6.1.2.1.25.3.2.1.5"
	OIDHrPrinterTable        = "1.3.6.1.2.1.25.3.5.1"
	OIDHrPrinterStatusCol    = "1.3.6.1.2.1.25.3.5.1.1"
	OIDHrPrinterErrorCol     = "1.3.6.1.2.1.25.3.5.1.2"
	OIDPrtGeneralSerialCol   = "1.3.6.1.2.1.43.5.1.1.17"
	OIDPrtMarkerLifeCountCol = "1.3.6.1.2.1.43.10.2.1.4"

	// prtMarkerSuppliesTable 各列，表索引为 hrDeviceIndex.prtMarkerSuppliesIndex
	OIDSuppliesTable       = "1.3.6.1.2.1.43.11.1.1"
	OIDSuppliesColorantIdx = "1.3.6.1.2.1.43.11.1.1.3"
	OIDSuppliesType        = "1.3.6.1.2.1.43.11.1.1.5"
	OIDSuppliesDescription = "1.3.6.1.2.1.43.11.1.1.6"
	OIDSuppliesUnit        = "1.3.6.1.2.1.43.11.1.1.7"
	OIDSuppliesMaxCapacity = "1.3.6.1.2.1.43.11.1.1.8"
	OIDSuppliesLevel       = "1.3.6.1.2.1.43.11.1.1.9"

	// prtMarkerColorantValue，索引为 hrDeviceIndex.prtMarkerColorantIndex
	OIDColorantValue = "1.3.6.1.2.1.43.12.1.1.4"

	// prtAlertDescription
	OIDAlertDescription = "1.3.6.1.2.1.43.18.1.1.8"

	// 仅用于脱敏：prtGeneralCurrentOperator、prtGeneralServicePerson、prtGeneralPrinterName、
	// prtConsoleDisplayBufferText
	oidPrtGeneralOperatorCol = "1.3.6.1.2.1.43.5.1.1.4"
	oidPrtGeneralServiceCol  = "1.3.6.1.2.1.43.5.1.1.5"
	oidPrtGeneralNameCol     = "1.3.6.1.2.1.43.5.1.1.16"
	oidPrtConsoleTextCol     = "1.3.6.1.2.1.43.16.5.1.2"

	// 打印机相关的子树，用于判断设备是否为打印机以及导出数据
	OIDPrinterMIB = "1.3.6.1.2.1.43"
)

// DumpRoots 是 dump 命令导出的子树。
var DumpRoots = []string{
	"1.3.6.1.2.1.1",    // system
	"1.3.6.1.2.1.25.3", // hrDevice（含 hrPrinter）
	"1.3.6.1.2.1.43",   // Printer-MIB
}

// supplyUnitPercent 是 PrtMarkerSuppliesSupplyUnitTC 中的 percent。
const supplyUnitPercent = 19

// supplyUnits 对应 PrtMarkerSuppliesSupplyUnitTC。
var supplyUnits = map[int]string{
	3: "tenThousandthsOfInches", 4: "micrometers", 7: "impressions", 8: "sheets",
	11: "hours", 12: "thousandthsOfOunces", 13: "tenthsOfGrams",
	14: "hundrethsOfFluidOunces", 15: "tenthsOfMilliliters", 16: "feet",
	17: "meters", 18: "items", 19: "percent",
}

// supplyTypes 对应 PrtMarkerSuppliesTypeTC。
var supplyTypes = map[int]string{
	1: "other", 2: "unknown", 3: "toner", 4: "wasteToner", 5: "ink",
	6: "inkCartridge", 7: "inkRibbon", 8: "wasteInk", 9: "opc", 10: "developer",
	11: "fuserOil", 12: "solidWax", 13: "ribbonWax", 14: "wasteWax", 15: "fuser",
	16: "coronaWire", 17: "fuserOilWick", 18: "cleanerUnit", 19: "fuserCleaningPad",
	20: "transferUnit", 21: "tonerCartridge", 22: "fuserOiler", 23: "water",
	24: "wasteWater", 25: "glueWaterAdditive", 26: "wastePaper", 27: "bindingSupply",
	28: "bandingSupply", 29: "stitchingWire", 30: "shrinkWrap", 31: "paperWrap",
	32: "staples", 33: "inserts", 34: "covers",
}
