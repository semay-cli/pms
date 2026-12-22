package xmljson

import "testing"

func TestConvertSOAP(t *testing.T) {
	x := `<?xml version="1.0"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
 <soap:Body>
  <cr:CheckCreditResponse status="ok">
   <cr:CreditScore>720</cr:CreditScore>
   <cr:Approved>true</cr:Approved>
   <cr:ReferenceId>00123</cr:ReferenceId>
   <cr:Flag>A</cr:Flag><cr:Flag>B</cr:Flag>
  </cr:CheckCreditResponse>
 </soap:Body>
</soap:Envelope>`
	doc, err := Convert([]byte(x))
	if err != nil {
		t.Fatal(err)
	}
	body := SOAPBody(doc).(map[string]any)
	r := body["CheckCreditResponse"].(map[string]any)
	if r["CreditScore"] != 720.0 || r["Approved"] != true || r["ReferenceId"] != "00123" || r["@status"] != "ok" {
		t.Errorf("unexpected conversion: %#v", r)
	}
	if flags, ok := r["Flag"].([]any); !ok || len(flags) != 2 {
		t.Errorf("repeated elements should be arrays: %#v", r["Flag"])
	}
	if _, isFault := SOAPFault(body); isFault {
		t.Error("not a fault")
	}
}

func TestFault(t *testing.T) {
	x := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>Unknown customer</faultstring></s:Fault></s:Body></s:Envelope>`
	doc, _ := Convert([]byte(x))
	msg, ok := SOAPFault(SOAPBody(doc))
	if !ok || msg != "Unknown customer" {
		t.Errorf("fault = %q %v", msg, ok)
	}
}
